// Package cleanup provides periodic maintenance for TrueNAS resources.
// Handles ISO cleanup (stale ISOs from old Talos versions) and orphan
// cleanup (VMs/zvols not tracked by any Omni MachineRequest).
package cleanup

import (
	"context"
	"path"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/client"
	"github.com/bearbinary/omni-infra-provider-truenas/internal/resources/meta"
	"github.com/bearbinary/omni-infra-provider-truenas/internal/telemetry"
)

var cleanupTracer = otel.Tracer("truenas-cleanup")

// Config holds cleanup configuration.
type Config struct {
	Pool              string
	ISODataset        string          // Full ZFS dataset path for default ISO cache (e.g. "tank/isos"). Defaults to "<Pool>/talos-iso".
	ExtraISODatasets  func() []string // Optional callback returning additional ISO dataset paths used by the provisioner.
	CleanupInterval   time.Duration   // How often to run cleanup (default: 1h)
	OrphanGracePeriod time.Duration   // How long to wait before cleaning orphans (default: 30m)
}

// LiveRequestIDsFunc returns the set of MachineRequest IDs that currently
// exist in Omni for this provider. The cleanup loop uses this as the
// AUTHORITATIVE source of truth for "what does Omni know about?" — a
// managed VM or zvol whose request-id is not in this set is an orphan,
// regardless of whether its partner side (VM↔zvol) is still present.
//
// Returning an error MUST cause the cleanup loop to SKIP orphan deletion
// for the cycle — never mass-delete on a transient Omni read failure.
// A nil callback (legacy / test) opts out of the live cross-reference
// path entirely; cleanup falls back to the partial-orphan heuristic
// (one side present, other side gone) only.
type LiveRequestIDsFunc func(ctx context.Context) (map[string]bool, error)

// Cleaner performs periodic cleanup of stale TrueNAS resources.
type Cleaner struct {
	client *client.Client
	config Config
	logger *zap.Logger
	// activeImageIDs is called to get the set of image IDs currently in use.
	activeImageIDs func() map[string]bool
	// liveRequestIDs is called to get the set of MachineRequest IDs
	// currently registered in Omni for this provider. May be nil; see
	// LiveRequestIDsFunc godoc for fall-back semantics.
	liveRequestIDs LiveRequestIDsFunc
}

// New creates a new Cleaner.
// activeImageIDs returns the set of image IDs currently in use (for ISO cleanup).
// liveRequestIDs returns the live MachineRequest set from Omni — pass nil to
// disable cross-reference cleanup and fall back to partial-orphan heuristics
// only (legacy behavior; safe but does not catch the "both-sides-alive,
// no-MachineRequest" double-orphan case).
func New(c *client.Client, cfg Config, logger *zap.Logger, activeImageIDs func() map[string]bool, liveRequestIDs LiveRequestIDsFunc) *Cleaner {
	if cfg.CleanupInterval == 0 {
		cfg.CleanupInterval = time.Hour
	}

	if cfg.OrphanGracePeriod == 0 {
		cfg.OrphanGracePeriod = 30 * time.Minute
	}

	return &Cleaner{
		client:         c,
		config:         cfg,
		logger:         logger.Named("cleanup"),
		activeImageIDs: activeImageIDs,
		liveRequestIDs: liveRequestIDs,
	}
}

// Run starts the periodic cleanup loop. Blocks until ctx is cancelled.
func (cl *Cleaner) Run(ctx context.Context) {
	ticker := time.NewTicker(cl.config.CleanupInterval)
	defer ticker.Stop()

	// Run once on startup after a short delay
	select {
	case <-time.After(5 * time.Minute):
		cl.runOnce(ctx)
	case <-ctx.Done():
		return
	}

	for {
		select {
		case <-ticker.C:
			cl.runOnce(ctx)
		case <-ctx.Done():
			return
		}
	}
}

func (cl *Cleaner) runOnce(ctx context.Context) {
	start := time.Now()
	cl.logger.Debug("cleanup cycle starting")

	cl.cleanupISOs(ctx)

	// Query managed zvols once for both orphan VM and orphan zvol cleanup.
	// This avoids duplicate pool.dataset.query calls with retrieve_user_props.
	managedZvols, err := cl.client.ListManagedZvols(ctx)
	if err != nil {
		cl.logger.Warn("failed to list managed zvols — skipping orphan cleanup", zap.Error(err))

		cl.logger.Debug("cleanup cycle complete", zap.Duration("elapsed", time.Since(start)))

		return
	}

	// Authoritative source: the MachineRequest IDs Omni currently knows
	// about. A managed resource whose request-id is NOT in this set is
	// an orphan even if its partner side (VM↔zvol) is still present —
	// catches the "both alive, no MachineRequest" double-orphan case
	// the partial-orphan heuristic alone would miss.
	//
	// Read failures MUST NOT cause mass deletion. We pass nil through to
	// the orphan functions, which then fall back to the partial-orphan
	// heuristic (safer but less aggressive). The Warn log surfaces the
	// degradation so operators can investigate before the next cycle.
	var live map[string]bool

	if cl.liveRequestIDs != nil {
		live, err = cl.liveRequestIDs(ctx)
		if err != nil {
			cl.logger.Warn("failed to fetch live MachineRequest set from Omni — orphan cleanup will use partial-orphan heuristic only this cycle (no double-orphan detection)", zap.Error(err))

			live = nil
		}
	}

	cl.cleanupOrphanVMs(ctx, managedZvols, live)

	// The datasets with static network settings go the same way as zvols. They
	// are not passed to cleanupOrphanVMs: a VM whose disk is gone is an orphan
	// even if its network settings are still there.
	seeds, err := cl.client.ListManagedSeeds(ctx)
	if err != nil {
		cl.logger.Warn("failed to list network settings datasets — leaving them for the next cycle", zap.Error(err))
	}

	cl.cleanupOrphanZvols(ctx, append(managedZvols, seeds...), live)

	cl.logger.Debug("cleanup cycle complete", zap.Duration("elapsed", time.Since(start)))
}

const (
	defaultISODatasetName = "talos-iso"
	isoHashPropertyPrefix = "org.omni:iso-sha256-"
)

// isoDatasetsToCheck returns the deduplicated, sorted list of ISO cache dataset
// paths to inspect during cleanup.
func (cl *Cleaner) isoDatasetsToCheck() []string {
	seen := make(map[string]struct{})

	if cl.config.ISODataset != "" {
		seen[cl.config.ISODataset] = struct{}{}
	} else if cl.config.Pool != "" {
		seen[cl.config.Pool+"/"+defaultISODatasetName] = struct{}{}
	}

	if cl.config.ExtraISODatasets != nil {
		for _, ds := range cl.config.ExtraISODatasets() {
			if ds != "" {
				seen[ds] = struct{}{}
			}
		}
	}

	datasets := make([]string, 0, len(seen))
	for ds := range seen {
		datasets = append(datasets, ds)
	}

	slices.Sort(datasets)

	return datasets
}

// cleanupISOs removes stale ISOs from configured and tracked ISO datasets.
// TrueNAS JSON-RPC doesn't expose a file delete method, so we check if ALL
// ISOs in a dataset are stale. If so, and the dataset is safe to recreate (no
// non-ISO files/directories, no child datasets, no attached ISOs, and no
// non-Omni ISOs), we recreate the dataset (delete + create), which removes all
// files.
func (cl *Cleaner) cleanupISOs(ctx context.Context) {
	ctx, span := cleanupTracer.Start(ctx, "cleanup.isos")
	defer span.End()

	activeIDs := cl.activeImageIDs()
	if activeIDs == nil {
		return
	}

	var (
		attached       map[string]bool
		attachedLoaded bool
		attachedErr    error
	)

	getAttached := func() (map[string]bool, error) {
		if !attachedLoaded {
			attached, attachedErr = cl.attachedISOs(ctx)
			attachedLoaded = true
		}

		return attached, attachedErr
	}

	for _, isoDataset := range cl.isoDatasetsToCheck() {
		cl.cleanupISODataset(ctx, span, isoDataset, activeIDs, getAttached)
	}
}

func (cl *Cleaner) cleanupISODataset(
	ctx context.Context,
	span trace.Span,
	isoDataset string,
	activeIDs map[string]bool,
	getAttached func() (map[string]bool, error),
) {
	isoDir := "/mnt/" + isoDataset

	files, err := cl.client.ListFiles(ctx, isoDir)
	if err != nil {
		cl.logger.Warn("failed to list ISOs for cleanup", zap.String("dataset", isoDataset), zap.Error(err))

		return
	}

	var (
		totalISOs, staleISOs int
		hasNonISOEntries     bool
		isoImageIDs          []string
	)

	for _, f := range files {
		if f.Type != "FILE" || !strings.HasSuffix(f.Name, ".iso") {
			hasNonISOEntries = true

			continue
		}

		totalISOs++

		imageID := strings.TrimSuffix(f.Name, ".iso")
		isoImageIDs = append(isoImageIDs, imageID)

		if !activeIDs[imageID] {
			staleISOs++
		}
	}

	if staleISOs == 0 {
		return
	}

	// Never wipe a dataset that contains non-ISO files or subdirectories —
	// RecreateDataset destroys the entire dataset.
	if hasNonISOEntries {
		cl.logger.Debug("skipping ISO cleanup — dataset contains non-ISO files or directories",
			zap.String("dataset", isoDataset),
		)

		return
	}

	// Only wipe if ALL ISOs are stale (no active ISOs to preserve)
	if staleISOs < totalISOs {
		cl.logger.Debug("skipping ISO cleanup — some ISOs are still active",
			zap.String("dataset", isoDataset),
			zap.Int("active", totalISOs-staleISOs),
		)

		return
	}

	// The provider only knows the images it used since it started. After a
	// restart that is none, while running VMs still have their ISO attached:
	// without the file they do not start again.
	attached, err := getAttached()
	if err != nil {
		cl.logger.Warn("failed to check which ISOs are attached to VMs — skipping ISO cleanup", zap.Error(err))

		return
	}

	for _, f := range files {
		if attached[f.Name] {
			cl.logger.Debug("skipping ISO cleanup — an ISO is attached to a VM",
				zap.String("dataset", isoDataset),
				zap.String("iso", f.Name),
			)

			return
		}
	}

	// Never wipe a dataset that has child datasets (e.g. VM zvols or nested
	// datasets when a user shares a parent dataset).
	children, err := cl.client.ListChildDatasets(ctx, isoDataset)
	if err != nil {
		cl.logger.Warn("failed to check child datasets — skipping ISO cleanup",
			zap.String("dataset", isoDataset),
			zap.Error(err),
		)

		return
	}

	if len(children) > 0 {
		cl.logger.Debug("skipping ISO cleanup — dataset has child datasets",
			zap.String("dataset", isoDataset),
			zap.Int("children", len(children)),
		)

		return
	}

	if !cl.verifyAllISOsOwned(ctx, isoDataset, isoImageIDs) {
		return
	}

	cl.logger.Debug("found stale ISOs",
		zap.String("dataset", isoDataset),
		zap.Int("stale", staleISOs),
		zap.Int("total", totalISOs),
		zap.Int("active", totalISOs-staleISOs),
	)

	span.SetAttributes(
		attribute.String("iso_dataset", isoDataset),
		attribute.Int("stale_isos", staleISOs),
		attribute.Int("total_isos", totalISOs),
	)

	cl.logger.Info("all ISOs are stale — recreating dataset",
		zap.String("dataset", isoDataset),
		zap.Int("removing", staleISOs),
	)

	if recreateErr := cl.client.RecreateDataset(ctx, isoDataset); recreateErr != nil {
		cl.logger.Warn("failed to recreate ISO dataset", zap.String("dataset", isoDataset), zap.Error(recreateErr))
		span.RecordError(recreateErr)
	} else if telemetry.CleanupISOsRemoved != nil {
		telemetry.CleanupISOsRemoved.Add(ctx, int64(staleISOs))
	}
}

// verifyAllISOsOwned checks that every ISO in isoDataset was uploaded by Omni
// (recorded via the TOFU hash ZFS user property) before allowing
// RecreateDataset to wipe the dataset. On custom ISO datasets (anything not
// ending in "/talos-iso"), ownership MUST be positively verified for every ISO
// so a shared dataset containing unrelated ISOs (e.g. Ubuntu, Proxmox) is never
// wiped. On the legacy dedicated "talos-iso" dataset, if no Omni hash
// properties exist at all (e.g. pre-TOFU cache), cleanup preserves legacy
// behavior; if any Omni hash property is present, every ISO must still match.
func (cl *Cleaner) verifyAllISOsOwned(ctx context.Context, isoDataset string, imageIDs []string) bool {
	isCustomDataset := !strings.HasSuffix(isoDataset, "/"+defaultISODatasetName)

	props, err := cl.client.GetDatasetUserProperties(ctx, isoDataset)
	if err != nil {
		cl.logger.Warn("failed to read ISO dataset properties — skipping ISO cleanup",
			zap.String("dataset", isoDataset),
			zap.Error(err),
		)

		return false
	}

	hasAnyOmniISOProp := false
	for k := range props {
		if strings.HasPrefix(k, isoHashPropertyPrefix) {
			hasAnyOmniISOProp = true

			break
		}
	}

	if !isCustomDataset && !hasAnyOmniISOProp {
		return true
	}

	for _, id := range imageIDs {
		if props[isoHashPropertyPrefix+id] == "" {
			cl.logger.Debug("skipping ISO cleanup — dataset contains non-Omni ISO",
				zap.String("dataset", isoDataset),
				zap.String("iso", id+".iso"),
			)

			return false
		}
	}

	return true
}

// attachedISOs returns the file names of the images in the CD-ROM drives of all
// VMs on the host.
func (cl *Cleaner) attachedISOs(ctx context.Context) (map[string]bool, error) {
	devices, err := cl.client.ListAllDevices(ctx)
	if err != nil {
		return nil, err
	}

	names := make(map[string]bool)

	for _, device := range devices {
		if dtype, _ := device.Attributes["dtype"].(string); dtype != "CDROM" {
			continue
		}

		if file, _ := device.Attributes["path"].(string); file != "" {
			names[path.Base(file)] = true
		}
	}

	return names, nil
}

// cleanupOrphanVMs finds and removes VMs that no longer have a legitimate
// MachineRequest backing them. Two orphan signals are considered:
//
//  1. Live cross-reference (preferred when liveRequests is non-nil): the
//     VM's request-id is NOT in the live MachineRequest set Omni currently
//     knows about. Catches the "both VM and zvol alive, no
//     MachineRequest" double-orphan case the partial-orphan heuristic
//     misses (was the f9xkk2 incident on 2026-04-28).
//
//  2. Partial-orphan heuristic (used always; sole signal when liveRequests
//     is nil): the VM exists but its backing zvol was deleted by a
//     completed Deprovision. Indicates a half-completed teardown where
//     vm.delete failed after pool.dataset.delete succeeded.
//
// liveRequests=nil means cross-reference is unavailable (Omni read failed
// this cycle, or the caller opted out). The function MUST still run with
// only the partial-orphan signal — never mass-delete on missing
// authoritative input.
func (cl *Cleaner) cleanupOrphanVMs(ctx context.Context, managedZvols []client.ManagedZvol, liveRequests map[string]bool) {
	ctx, span := cleanupTracer.Start(ctx, "cleanup.orphanVMs")
	defer span.End()

	vms, err := cl.client.ListVMs(ctx)
	if err != nil {
		cl.logger.Warn("failed to list VMs for orphan cleanup", zap.Error(err))

		return
	}

	// Build a set of request IDs from managed zvols for fast lookup
	managedRequestIDs := make(map[string]bool, len(managedZvols))
	for _, z := range managedZvols {
		managedRequestIDs[z.RequestID] = true
	}

	for _, vm := range vms {
		cl.maybeDeleteOrphanVM(ctx, vm, managedRequestIDs, liveRequests, span)
	}
}

// maybeDeleteOrphanVM evaluates a single VM against the orphan-detection
// rules and removes it when both signals confirm orphan status. Lifted out
// of cleanupOrphanVMs so the outer loop is a flat iteration — the rule
// logic is the part with all the branches.
func (cl *Cleaner) maybeDeleteOrphanVM(ctx context.Context, vm client.VM, managedRequestIDs, liveRequests map[string]bool, span trace.Span) {
	if !meta.IsOmniVMName(vm.Name) {
		return
	}

	// Authoritative source for request-id is the VM description written at
	// create time by `omniVMDescription`. Name-based derivation (used pre-
	// v0.15.3) silently miscomputed the id on v0.15+ VMs because it left
	// the `<providerID>_` namespacing segment in place — observed in prod
	// post-v0.15.0: 7+ freshly-created cluster members killed by the
	// orphan sweep minutes after provision finished.
	requestID := meta.ParseRequestIDFromDescription(vm.Description)
	if requestID == "" {
		// Legacy v0.14 VM or look-alike; not safe to delete from this path.
		cl.logger.Debug("skipping VM without request-id in description",
			zap.String("name", vm.Name),
			zap.Int("id", vm.ID),
		)

		return
	}

	// Two orphan signals (see cleanupOrphanVMs godoc):
	//   reason="no_machine_request"   — live cross-reference disagreement
	//   reason="backing_zvol_missing" — partial deprovision left a VM behind
	var reason string

	switch {
	case liveRequests != nil && !liveRequests[requestID]:
		reason = "no_machine_request"
	case !managedRequestIDs[requestID]:
		reason = "backing_zvol_missing"
	default:
		return
	}

	cl.logger.Info("removing orphan VM",
		zap.String("name", vm.Name),
		zap.Int("id", vm.ID),
		zap.String("request_id", requestID),
		zap.String("reason", reason),
	)

	if err := cl.client.StopVM(ctx, vm.ID, true); err != nil && !client.IsNotFound(err) {
		cl.logger.Warn("failed to stop orphan VM", zap.Int("id", vm.ID), zap.Error(err))
		span.RecordError(err)
	}

	if err := cl.client.DeleteVM(ctx, vm.ID); err != nil {
		cl.logger.Warn("failed to delete orphan VM", zap.Int("id", vm.ID), zap.Error(err))
		span.RecordError(err)
	} else if telemetry.CleanupOrphanVMs != nil {
		telemetry.CleanupOrphanVMs.Add(ctx, 1)
	}
}

// cleanupOrphanZvols finds and removes managed zvols whose MachineRequest
// is gone. Two orphan signals (mirrors cleanupOrphanVMs):
//
//  1. Live cross-reference (preferred when liveRequests is non-nil): the
//     zvol's request-id is NOT in the live MachineRequest set Omni
//     currently knows about.
//  2. Partial-orphan heuristic (always evaluated): the zvol exists but
//     its corresponding VM is gone — completed Deprovision that failed
//     mid-zvol-cleanup.
//
// Naming-shape compatibility: v0.14 VMs were named omni_<requestID>;
// v0.15+ VMs are namespaced as omni_<providerID>_<requestID>. Both
// shapes are matched so the partial-orphan check survives a live
// rolling upgrade across the v0.14→v0.15 boundary.
func (cl *Cleaner) cleanupOrphanZvols(ctx context.Context, managedZvols []client.ManagedZvol, liveRequests map[string]bool) {
	ctx, span := cleanupTracer.Start(ctx, "cleanup.orphanZvols")
	defer span.End()

	if len(managedZvols) == 0 {
		return
	}

	// Build a set of VM names for fast lookup
	vms, err := cl.client.ListVMs(ctx)
	if err != nil {
		cl.logger.Warn("failed to list VMs for orphan zvol cleanup", zap.Error(err))

		return
	}

	vmNames := make(map[string]bool, len(vms))
	for _, vm := range vms {
		vmNames[vm.Name] = true
	}

	for _, zvol := range managedZvols {
		// Check if the corresponding VM still exists. Try both the v0.15+
		// namespaced name and the legacy v0.14 shape so orphan detection keeps
		// working across an upgrade. The zvol ownership tag is the
		// authoritative answer; matching either name just tells us "VM still
		// exists under either naming convention".
		newVMName := meta.BuildVMName(meta.ProviderID, zvol.RequestID)
		legacyVMName := "omni_" + strings.ReplaceAll(zvol.RequestID, "-", "_")

		vmExists := vmNames[newVMName] || vmNames[legacyVMName]

		var reason string

		switch {
		case liveRequests != nil && !liveRequests[zvol.RequestID]:
			reason = "no_machine_request"
		case !vmExists:
			reason = "vm_deleted"
		default:
			// Both checks pass: zvol has a live MachineRequest AND
			// a backing VM. Legitimate; skip.
			continue
		}

		cl.logger.Info("removing orphan zvol",
			zap.String("path", zvol.Path),
			zap.String("request_id", zvol.RequestID),
			zap.String("expected_vm", newVMName),
			zap.String("reason", reason),
		)

		if err := cl.client.DeleteDataset(ctx, zvol.Path); err != nil {
			cl.logger.Warn("failed to delete orphan zvol", zap.String("path", zvol.Path), zap.Error(err))
			span.RecordError(err)
		} else if telemetry.CleanupOrphanZvols != nil {
			telemetry.CleanupOrphanZvols.Add(ctx, 1)
		}
	}
}
