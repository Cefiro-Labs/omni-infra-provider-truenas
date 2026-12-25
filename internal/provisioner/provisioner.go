// Package provisioner implements the TrueNAS infra provider core.
package provisioner

import (
	"net/netip"
	"sync"
	"time"

	"github.com/cosi-project/runtime/pkg/state"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/client"
	"github.com/bearbinary/omni-infra-provider-truenas/internal/resources"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"golang.org/x/sync/singleflight"
)

// ProviderConfig holds the provider-level configuration that applies to all VMs.
type ProviderConfig struct {
	DefaultPool             string
	DefaultVMDataset        string // Default dataset path under pool for VM zvols (default: "omni-vms")
	DefaultISOPool          string // Optional default pool for ISO cache (defaults to MachineClass pool)
	DefaultISODataset       string // Default dataset path under ISO pool for Talos ISOs (default: "talos-iso")
	DefaultNetworkInterface string // Bridge, VLAN, or physical interface for VM NICs
	DefaultBootMethod       string
	GracefulShutdownTimeout time.Duration // How long to wait for ACPI shutdown before force (0 or negative: force immediately)
	PollInterval            time.Duration // How often to poll VM state during graceful shutdown (default: 2s)
	MaxErrorRecoveries      int           // Max consecutive ERROR state recoveries before deprovisioning a VM (default: 5, negative=disable)
	MaxStartOOMAttempts     int           // Max consecutive vm.start ENOMEM retries before returning a permanent error (default: 5, negative=disable)
}

// Provisioner implements the Omni provision.Provisioner interface for TrueNAS.
type Provisioner struct {
	client   *client.Client
	config   ProviderConfig
	isoGroup singleflight.Group

	// Track active resources for cleanup
	mu                 sync.RWMutex
	activeImageIDs     map[string]bool
	activeVMNames      map[string]bool
	trackedISODatasets map[string]bool

	// Circuit breaker: track consecutive ERROR recoveries per VM ID
	errorMu     sync.Mutex
	errorCounts map[int]int

	// Circuit breaker: track consecutive vm.start ENOMEM retries keyed by
	// VM name. Distinct from errorCounts because the VM ID isn't stable
	// across the pre-creation path (preflight reject before VM exists) and
	// we want the counter to survive a `clearVMErrors` (those track
	// ERROR-state recovery, not OOM-budgeted retries). vmName maps 1:1 to
	// the MachineRequest ID via meta.BuildVMName, so it's a stable key
	// across reconciles for the same request.
	oomMu     sync.Mutex
	oomCounts map[string]int

	// machineState reads the provider's own Machine resources in Omni, which
	// hold the addresses assigned from IP pools.
	machineState state.State

	// operatorState reads clusters in Omni. It needs an Operator key and is nil
	// without one.
	operatorState state.State

	// ipMu serializes IP pool allocations. pendingIPs are the addresses handed
	// out by this process, which Omni may not have stored yet.
	ipMu       sync.Mutex
	pendingIPs map[netip.Addr]string

	// passthroughMu is held from picking a free host device until it is
	// attached, so two machines never get the same one.
	passthroughMu sync.Mutex
}

// Option configures optional dependencies of a Provisioner.
type Option func(*Provisioner)

// WithMachineState sets the Omni state opened with the provider's own key. It is
// required for IP pools.
func WithMachineState(st state.State) Option {
	return func(p *Provisioner) { p.machineState = st }
}

// WithOperatorState sets an Omni state opened with an Operator key. With it, the
// Talos config format is chosen by the version a cluster was created with
// instead of the version of the machine.
func WithOperatorState(st state.State) Option {
	return func(p *Provisioner) { p.operatorState = st }
}

// NewProvisioner creates a new TrueNAS provisioner.
func NewProvisioner(c *client.Client, cfg ProviderConfig, opts ...Option) *Provisioner {
	if cfg.MaxErrorRecoveries == 0 {
		cfg.MaxErrorRecoveries = 5
	}

	if cfg.MaxStartOOMAttempts == 0 {
		cfg.MaxStartOOMAttempts = 5
	}

	p := &Provisioner{
		client:             c,
		config:             cfg,
		activeImageIDs:     make(map[string]bool),
		activeVMNames:      make(map[string]bool),
		trackedISODatasets: make(map[string]bool),
		errorCounts:        make(map[int]int),
		oomCounts:          make(map[string]int),
		pendingIPs:         make(map[netip.Addr]string),
	}

	for _, opt := range opts {
		opt(p)
	}

	return p
}

// recordVMError increments the consecutive error count for a VM.
// Returns the new count.
func (p *Provisioner) recordVMError(vmID int) int {
	p.errorMu.Lock()
	defer p.errorMu.Unlock()

	p.errorCounts[vmID]++

	return p.errorCounts[vmID]
}

// clearVMErrors resets the error count for a VM (called when VM reaches RUNNING).
func (p *Provisioner) clearVMErrors(vmID int) {
	p.errorMu.Lock()
	defer p.errorMu.Unlock()

	delete(p.errorCounts, vmID)
}

// recordOOMAttempt increments the consecutive vm.start ENOMEM retry count
// for a given VM. Returns the new count.
func (p *Provisioner) recordOOMAttempt(vmName string) int {
	p.oomMu.Lock()
	defer p.oomMu.Unlock()

	p.oomCounts[vmName]++

	return p.oomCounts[vmName]
}

// clearOOMAttempts resets the OOM retry count (called once vm.start succeeds
// or the request is deprovisioned). Keeps the map from accumulating dead
// entries for terminated MachineRequests across long-lived providers.
func (p *Provisioner) clearOOMAttempts(vmName string) {
	p.oomMu.Lock()
	defer p.oomMu.Unlock()

	delete(p.oomCounts, vmName)
}

// TrackImageID records an image ID as actively in use.
func (p *Provisioner) TrackImageID(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.activeImageIDs == nil {
		p.activeImageIDs = make(map[string]bool)
	}

	p.activeImageIDs[id] = true
}

// TrackISODataset records an ISO cache dataset path (e.g. "tank/isos") used
// during provisioning so background ISO cleanup can cover custom per-class
// datasets in addition to the provider default.
func (p *Provisioner) TrackISODataset(dataset string) {
	if dataset == "" {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.trackedISODatasets == nil {
		p.trackedISODatasets = make(map[string]bool)
	}

	p.trackedISODatasets[dataset] = true
}

// TrackedISODatasets returns a snapshot of ISO dataset paths seen by this
// provisioner.
func (p *Provisioner) TrackedISODatasets() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()

	result := make([]string, 0, len(p.trackedISODatasets))
	for ds := range p.trackedISODatasets {
		result = append(result, ds)
	}

	return result
}

// TrackVMName records a VM name as actively tracked by Omni.
func (p *Provisioner) TrackVMName(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.activeVMNames[name] = true
}

// UntrackVMName removes a VM name from tracking (called on deprovision).
func (p *Provisioner) UntrackVMName(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	delete(p.activeVMNames, name)
}

// ActiveImageIDs returns a snapshot of currently active image IDs.
func (p *Provisioner) ActiveImageIDs() map[string]bool {
	p.mu.RLock()
	defer p.mu.RUnlock()

	result := make(map[string]bool, len(p.activeImageIDs))
	for k, v := range p.activeImageIDs {
		result[k] = v
	}

	return result
}

// ActiveVMNames returns a snapshot of currently active VM names.
func (p *Provisioner) ActiveVMNames() map[string]bool {
	p.mu.RLock()
	defer p.mu.RUnlock()

	result := make(map[string]bool, len(p.activeVMNames))
	for k, v := range p.activeVMNames {
		result[k] = v
	}

	return result
}

// ProvisionSteps returns the ordered provision steps.
func (p *Provisioner) ProvisionSteps() []provision.Step[*resources.Machine] {
	return []provision.Step[*resources.Machine]{
		provision.NewStep("createSchematic", p.stepCreateSchematic),
		provision.NewStep("uploadISO", p.stepUploadISO),
		provision.NewStep("allocateIPs", p.stepAllocateIPs),
		provision.NewStep("createVM", p.stepCreateVM),
		provision.NewStep("healthCheck", p.stepHealthCheck),
	}
}
