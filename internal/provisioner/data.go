package provisioner

import (
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

// Data is the provider custom machine config from the MachineClass.
// Fields map to the schema.json that is reported to Omni.

// AdditionalNIC describes an extra NIC to attach to the VM beyond the primary.
// All NICs (primary and additional) receive a deterministic MAC derived from
// the machine request ID so DHCP reservations survive reprovisioning.
//
// There is no field for a single static address by design. A MachineClass is
// shared across every worker in a MachineSet, so one address placed here would
// be claimed by N workers simultaneously and collide. IPPool gives each worker
// an address of its own; without it, DHCP reservations on the upstream router
// pin a worker to a known IP — the deterministic MAC keeps the reservation
// stable across reprovision.
type AdditionalNIC struct {
	NetworkInterface string `yaml:"network_interface"` // Required: bridge, VLAN, or physical interface
	Type             string `yaml:"type,omitempty"`    // VIRTIO (default) or E1000
	MTU              int    `yaml:"mtu,omitempty"`     // MTU size (default: 0 = use host default, typically 1500). Set to 9000 for jumbo frames.

	// DHCP controls whether Talos runs a DHCPv4 client on this NIC.
	//   - nil / unset → DHCP is enabled (golden-path default)
	//   - explicit true  → same as default; documents intent
	//   - explicit false → link is attached but left unconfigured. For
	//                      advanced users who will configure the NIC via
	//                      their own config patch (bond slave, VLAN parent,
	//                      manual static config applied per-node, …).
	// Without an affirmative config, Talos brings additional NICs up with
	// link-local IPv6 only.
	DHCP *bool `yaml:"dhcp,omitempty"`

	// IPPool gives this NIC a static address from a range, for example
	// "10.20.0.50-10.20.0.99/24". It replaces DHCP on the NIC. No gateway: the
	// default route stays on the primary NIC.
	IPPool string `yaml:"ip_pool,omitempty"`
}

// Default dataset paths under the ZFS pool when the user does not specify
// explicit vm_dataset / iso_dataset paths (or legacy dataset_prefix).
const (
	DefaultVMDataset  = "omni-vms"
	DefaultISODataset = "talos-iso"
)

// AdditionalDisk describes an extra disk to attach to the VM beyond the root disk.
type AdditionalDisk struct {
	Size          int    `yaml:"size"`                     // Size in GiB (required)
	Pool          string `yaml:"pool,omitempty"`           // Pool override (defaults to primary pool)
	Dataset       string `yaml:"dataset,omitempty"`        // Exact dataset path under pool for this disk (overrides vm_dataset and dataset_prefix)
	DatasetPrefix string `yaml:"dataset_prefix,omitempty"` // Deprecated: dataset prefix override (use dataset instead)
	Encrypted     bool   `yaml:"encrypted,omitempty"`      // Per-disk encryption toggle

	// Name sets the Talos UserVolumeConfig name emitted for this disk. The
	// volume is mounted at /var/mnt/<name> inside the guest. Default: data-N
	// (1-indexed). Setting this to "longhorn" matches the default Longhorn
	// defaultDataPath = /var/mnt/longhorn.
	Name string `yaml:"name,omitempty"`

	// Filesystem for the emitted UserVolumeConfig. "xfs" (default) or "ext4".
	// Longhorn recommends xfs for best performance on modern kernels.
	Filesystem string `yaml:"filesystem,omitempty"`

	// IOType is the QEMU I/O backend of this disk. Defaults to disk_iotype.
	IOType string `yaml:"iotype,omitempty"`
}

type Data struct {
	Pool             string   `yaml:"pool,omitempty"`
	VMDataset        string   `yaml:"vm_dataset,omitempty"`        // Exact dataset path under pool for VM zvols (default: "omni-vms")
	ISOPool          string   `yaml:"iso_pool,omitempty"`          // Optional ZFS pool for Talos ISO cache (defaults to pool)
	ISODataset       string   `yaml:"iso_dataset,omitempty"`       // Exact dataset path under iso_pool for Talos ISOs (default: "talos-iso")
	NetworkInterface string   `yaml:"network_interface,omitempty"` // Primary NIC: bridge, VLAN, or physical interface
	BootMethod       string   `yaml:"boot_method,omitempty"`
	Architecture     string   `yaml:"architecture,omitempty"`
	Extensions       []string `yaml:"extensions,omitempty"` // Additional Talos system extensions beyond the defaults
	Encrypted        bool     `yaml:"encrypted,omitempty"`  // Enable ZFS native encryption on the VM zvol
	CPUs             int      `yaml:"cpus,omitempty"`       // Total virtual CPUs
	Memory           int      `yaml:"memory,omitempty"`

	// CPU topology shown to the guest. CPUs stays the total: the number of
	// sockets is cpus / (cores × threads). Unset keeps one core per socket.
	Cores   int `yaml:"cores,omitempty"`
	Threads int `yaml:"threads,omitempty"`

	// CPUSet restricts the VM to a set of host CPUs ("0-3,8"). With PinVCPUs
	// each virtual CPU is bound to one of them, which needs as many host CPUs
	// as the VM has virtual ones. NodeSet restricts its memory to NUMA nodes.
	CPUSet   string `yaml:"cpuset,omitempty"`
	PinVCPUs bool   `yaml:"pin_vcpus,omitempty"`
	NodeSet  string `yaml:"nodeset,omitempty"`

	// TPM adds an emulated TPM 2.0, for example for TPM-sealed disk encryption.
	TPM bool `yaml:"tpm,omitempty"`

	// MinMemory is the optional soft floor (MiB) for guest RAM. When set,
	// TrueNAS launches the VM with `min_memory` MiB reserved and balloons
	// up to `memory` as host RAM is available. When unset (the default),
	// `memory` is treated as a hard reservation and vm.start fails with
	// ENOMEM if the host can't lock the full amount. Must be >= 1024 and
	// <= memory when set. The Talos kernel does not auto-load
	// virtio-balloon, so without explicit guest-side enablement the VM
	// will run with min_memory's reservation and `memory` becomes a
	// ceiling that's never reached — set min_memory to whatever Talos
	// actually needs (1–2 GiB for workers, more for control planes).
	MinMemory int `yaml:"min_memory,omitempty"`

	DiskSize int `yaml:"disk_size,omitempty"`

	// DiskIOType is the QEMU I/O backend of the VM's disks: THREADS (TrueNAS
	// default), NATIVE or IO_URING.
	DiskIOType string `yaml:"disk_iotype,omitempty"`

	// PCIDevices and USBDevices pass host devices through. A device belongs to
	// one VM at a time. PCIDevicesPerMachine is how many of the listed cards
	// each machine gets; 0 gives every machine all of them, which only suits a
	// single machine.
	PCIDevices           []string `yaml:"pci_devices,omitempty"`
	PCIDevicesPerMachine int      `yaml:"pci_devices_per_machine,omitempty"`
	USBDevices           []string `yaml:"usb_devices,omitempty"`

	// IPPool gives the primary NIC a static address from a range, for example
	// "192.168.1.50-192.168.1.99/24", instead of DHCP. Gateway is required with
	// it, because the node has to reach Omni. Nameservers default to the ones
	// built into Talos.
	IPPool      string   `yaml:"ip_pool,omitempty"`
	Gateway     string   `yaml:"gateway,omitempty"`
	Nameservers []string `yaml:"nameservers,omitempty"`

	// DatasetPrefix is a deprecated ZFS dataset path prefix under the pool.
	// Prefer vm_dataset and iso_dataset, which select the exact dataset paths
	// without appending /omni-vms or /talos-iso.
	//
	// When DatasetPrefix is set and vm_dataset / iso_dataset are empty, zvols
	// are created at <pool>/<dataset_prefix>/omni-vms/<request-id> and ISOs are
	// cached at <iso_pool>/<dataset_prefix>/talos-iso/.
	// Example: "previewk8/k8" places zvols at default/previewk8/k8/omni-vms/...
	DatasetPrefix string `yaml:"dataset_prefix,omitempty"`

	// Multi-disk: attach additional data disks beyond the root disk
	AdditionalDisks []AdditionalDisk `yaml:"additional_disks,omitempty"`

	// Multi-NIC: attach additional NICs for network segmentation
	AdditionalNICs []AdditionalNIC `yaml:"additional_nics,omitempty"`

	// Multihoming: pin etcd/kubelet to specific subnets when multiple NICs are present
	// Comma-separated CIDRs, e.g., "192.168.100.0/24" or "192.168.100.0/24,fd00::/64"
	AdvertisedSubnets string `yaml:"advertised_subnets,omitempty"`

	// StorageDiskSize adds a dedicated data disk (in GiB) for persistent storage (Longhorn).
	// Equivalent to additional_disks: [{size: N}].
	StorageDiskSize int `yaml:"storage_disk_size,omitempty"`
}

// ApplyDefaults fills in zero values from the provider config.
func (d *Data) ApplyDefaults(cfg ProviderConfig) {
	if d.CPUs == 0 {
		d.CPUs = 2
	}

	if d.Memory == 0 {
		d.Memory = 4096
	}

	if d.DiskSize == 0 {
		d.DiskSize = 40
	}

	if d.Pool == "" {
		d.Pool = cfg.DefaultPool
	}

	if d.ISOPool == "" {
		d.ISOPool = cfg.DefaultISOPool
	}

	if d.VMDataset == "" && d.DatasetPrefix == "" && cfg.DefaultVMDataset != "" {
		d.VMDataset = cfg.DefaultVMDataset
	}

	if d.ISODataset == "" && d.DatasetPrefix == "" && cfg.DefaultISODataset != "" {
		d.ISODataset = cfg.DefaultISODataset
	}

	if d.NetworkInterface == "" {
		d.NetworkInterface = cfg.DefaultNetworkInterface
	}

	if d.BootMethod == "" {
		d.BootMethod = cfg.DefaultBootMethod
	}

	if d.BootMethod == "" {
		d.BootMethod = "UEFI"
	}

	if d.Architecture == "" {
		d.Architecture = "amd64"
	}

	// Expand storage_disk_size into additional_disks[0].
	// This is a convenience shorthand for adding a dedicated data disk for Longhorn:
	// the emitted UserVolumeConfig is named "longhorn" so the volume mounts at
	// /var/mnt/longhorn, which matches Longhorn's defaultDataPath. The
	// provisioner also emits a Longhorn operational patch (iscsi_tcp kernel
	// module + /var/lib/longhorn bind mount + vm.overcommit_memory sysctl)
	// when it sees a disk named "longhorn" — see buildLonghornOperationalPatch.
	if d.StorageDiskSize > 0 {
		storageDisk := AdditionalDisk{Size: d.StorageDiskSize, Name: LonghornVolumeName}
		d.AdditionalDisks = append([]AdditionalDisk{storageDisk}, d.AdditionalDisks...)
		d.StorageDiskSize = 0 // consumed — prevent double-expansion
	}

	// Fill defaults for each additional disk. Index assignment happens after
	// any prepended storage_disk_size expansion so names stay 1-based and stable.
	for i := range d.AdditionalDisks {
		if d.AdditionalDisks[i].Name == "" {
			d.AdditionalDisks[i].Name = fmt.Sprintf("data-%d", i+1)
		}

		if d.AdditionalDisks[i].Filesystem == "" {
			d.AdditionalDisks[i].Filesystem = "xfs"
		}

		if d.AdditionalDisks[i].IOType == "" {
			d.AdditionalDisks[i].IOType = d.DiskIOType
		}
	}
}

// BasePath returns the ZFS dataset root for this machine config.
// If DatasetPrefix is set, returns "<pool>/<prefix>", otherwise just "<pool>".
func (d *Data) BasePath() string {
	if d.DatasetPrefix != "" {
		return d.Pool + "/" + d.DatasetPrefix
	}

	return d.Pool
}

// EffectiveISOPool returns the ZFS pool used for caching Talos ISOs.
// Uses ISOPool when configured, otherwise falls back to Pool.
func (d *Data) EffectiveISOPool() string {
	if d.ISOPool != "" {
		return d.ISOPool
	}

	return d.Pool
}

// VMDatasetPath returns the full ZFS dataset path (including pool) where VM
// zvols and static-IP seed datasets are stored.
//
// Precedence:
//  1. vm_dataset -> "<pool>/<vm_dataset>"
//  2. dataset_prefix (deprecated) -> "<pool>/<dataset_prefix>/omni-vms"
//  3. default -> "<pool>/omni-vms"
func (d *Data) VMDatasetPath() string {
	if d.VMDataset != "" {
		return d.Pool + "/" + d.VMDataset
	}

	if d.DatasetPrefix != "" {
		return d.Pool + "/" + d.DatasetPrefix + "/" + DefaultVMDataset
	}

	return d.Pool + "/" + DefaultVMDataset
}

// ISODatasetPath returns the full ZFS dataset path (including pool) where
// Talos ISOs are cached.
//
// Precedence:
//  1. iso_dataset -> "<iso_pool>/<iso_dataset>"
//  2. dataset_prefix (deprecated) -> "<iso_pool>/<dataset_prefix>/talos-iso"
//  3. default -> "<iso_pool>/talos-iso"
func (d *Data) ISODatasetPath() string {
	isoPool := d.EffectiveISOPool()

	if d.ISODataset != "" {
		return isoPool + "/" + d.ISODataset
	}

	if d.DatasetPrefix != "" {
		return isoPool + "/" + d.DatasetPrefix + "/" + DefaultISODataset
	}

	return isoPool + "/" + DefaultISODataset
}

// DiskDatasetPath returns the full ZFS dataset path (including pool) where an
// additional disk zvol is created.
//
// Precedence:
//  1. disk.Dataset -> "<diskPool>/<disk.Dataset>"
//  2. disk.DatasetPrefix (deprecated) -> "<diskPool>/<disk.DatasetPrefix>/omni-vms"
//  3. MachineClass vm_dataset -> "<diskPool>/<vm_dataset>"
//  4. MachineClass dataset_prefix (deprecated) -> "<diskPool>/<dataset_prefix>/omni-vms"
//  5. default -> "<diskPool>/omni-vms"
func (d *Data) DiskDatasetPath(disk AdditionalDisk) string {
	diskPool := disk.Pool
	if diskPool == "" {
		diskPool = d.Pool
	}

	if disk.Dataset != "" {
		return diskPool + "/" + disk.Dataset
	}

	if disk.DatasetPrefix != "" {
		return diskPool + "/" + disk.DatasetPrefix + "/" + DefaultVMDataset
	}

	if d.VMDataset != "" {
		return diskPool + "/" + d.VMDataset
	}

	if d.DatasetPrefix != "" {
		return diskPool + "/" + d.DatasetPrefix + "/" + DefaultVMDataset
	}

	return diskPool + "/" + DefaultVMDataset
}

// ValidateDatasetPath validates a relative ZFS dataset path (e.g. "vms" or
// "vms/omni-vms"). Exported so the CLI can validate env var defaults with the
// exact same rules as MachineClass fields.
func ValidateDatasetPath(field, value string) error {
	return validateDatasetPrefixSegments(field, value, true)
}

// ValidateSafeName validates a single ZFS identifier (e.g. a pool name).
func ValidateSafeName(field, value string) error {
	return validateSafeName(field, value)
}

// cachedKnownFields is computed once at init time since Data struct tags never change.
var cachedKnownFields = func() map[string]bool {
	fields := make(map[string]bool)
	t := reflect.TypeOf(Data{})

	for i := range t.NumField() {
		tag := t.Field(i).Tag.Get("yaml")
		if tag == "" || tag == "-" {
			continue
		}

		name := strings.Split(tag, ",")[0]
		fields[name] = true
	}

	return fields
}()

// knownFields returns the set of known YAML field names from the Data struct tags.
func knownFields() map[string]bool {
	return cachedKnownFields
}

// UnknownFields returns field names present in rawData that are not recognized by the Data struct.
func UnknownFields(rawData map[string]any) []string {
	known := knownFields()
	var unknown []string

	for key := range rawData {
		if !known[key] {
			unknown = append(unknown, key)
		}
	}

	return unknown
}

// safeNameRe matches ZFS-safe identifiers: alphanumeric, hyphens, underscores, dots.
// No slashes, spaces, or special characters that could enable path traversal.
var safeNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// validateSafeName checks that a user-provided name is safe for use in filesystem paths and API calls.
func validateSafeName(field, value string) error {
	if value == "" {
		return nil
	}

	if !safeNameRe.MatchString(value) {
		return fmt.Errorf("%s contains unsafe characters: %q — only alphanumeric, hyphens, underscores, and dots are allowed", field, value)
	}

	return nil
}

// MinDiskSizeGiB is the minimum allowed size for any additional data disk
// (a disk attached alongside the Talos system disk). 5 GiB is enough for
// small data volumes, log sidecars, and test fixtures; workloads that
// need more tune per-MachineClass via `additional_disks`.
const MinDiskSizeGiB = 5

// MinRootDiskSizeGiB is the floor for the VM's primary (OS / system)
// disk. Must be large enough to hold the Talos image plus every image
// a Kubernetes control-plane node pulls during cluster bootstrap:
// kube-apiserver, kube-controller-manager, kube-scheduler, etcd, the
// kubelet sidecars, the CNI image, CoreDNS, and an overhead margin
// for update layering. Empirically 20 GiB is the smallest number
// where a CP node survives a full 1.30+ bootstrap without the kubelet
// hitting DiskPressure-triggered image garbage collection mid-install.
//
// Observed failure mode when this was set to 5 GiB (the additional-disk
// floor applied to the root): control-plane nodes entered a loop of
// "failed to pull image: no space left on device" → GC → re-pull, and
// etcd never came up because its image was evicted mid-write.
//
// Workers could technically get away with less, but the simpler policy
// is one root-disk minimum for every role — a 20 GiB zvol is negligible
// overhead on any TrueNAS pool we ship against.
const MinRootDiskSizeGiB = 20

// MaxDiskSizeGiB mirrors the JSON schema ceiling (1 PiB). Schema is the UX-level
// gate; this Go-side check is defense-in-depth for callers that bypass schema
// validation (direct COSI edits, legacy MachineClass payloads).
const MaxDiskSizeGiB = 1048576

// MaxCPUs and MaxMemoryMiB mirror the schema ceilings and protect int arithmetic
// downstream (byte conversion, pool capacity planning) from silent overflow.
const (
	MaxCPUs      = 512
	MaxMemoryMiB = 16777216
	MinMemoryMiB = 1024
)

// MaxAdditionalNICs caps per-MachineClass input size. Without it a
// MachineClass with 10k entries serializes to a multi-MB ConfigPatchRequest
// resource that Omni stores and every reconcile re-fetches — trivial
// operator-input DoS vector. 16 is the TrueNAS practical ceiling for NICs
// on a single VM.
const MaxAdditionalNICs = 16

// Validate checks the Data config for logical errors. The body is split
// into focused validators (resources / disks / names / NICs) so a future
// field addition only touches the relevant helper, and so each branch of
// the cognitive-complexity budget stays under 15.
func (d *Data) Validate() error {
	if err := d.validateCPU(); err != nil {
		return err
	}
	if err := d.validateCPUPlacement(); err != nil {
		return err
	}
	if err := d.validateMemory(); err != nil {
		return err
	}
	if err := d.validateRootAndStorageDisk(); err != nil {
		return err
	}
	if err := validateExtensions(d.Extensions); err != nil {
		return err
	}
	if err := d.validatePathNames(); err != nil {
		return err
	}
	if err := d.validateAdditionalDisks(); err != nil {
		return err
	}
	if err := d.validatePassthrough(); err != nil {
		return err
	}
	if err := d.validateAdditionalNICs(); err != nil {
		return err
	}
	return d.validateAddressing()
}

func (d *Data) validateCPU() error {
	if d.CPUs < 0 {
		return fmt.Errorf("cpus must be >= 0, got %d", d.CPUs)
	}
	if d.CPUs > MaxCPUs {
		return fmt.Errorf("cpus must be <= %d, got %d", MaxCPUs, d.CPUs)
	}
	return nil
}

// sockets returns the number of CPU sockets of the guest.
func (d *Data) sockets() int {
	return d.CPUs / (max(d.Cores, 1) * max(d.Threads, 1))
}

// validateCPUPlacement checks the topology and pinning fields. They describe
// the total of cpus, so a combination that does not add up is an error rather
// than a VM with a different size than requested.
func (d *Data) validateCPUPlacement() error {
	if d.Cores < 0 || d.Threads < 0 {
		return fmt.Errorf("cores and threads must be >= 0, got %d and %d", d.Cores, d.Threads)
	}

	if d.Cores > MaxCPUs || d.Threads > MaxCPUs {
		return fmt.Errorf("cores and threads must be <= %d, got %d and %d", MaxCPUs, d.Cores, d.Threads)
	}

	if perSocket := max(d.Cores, 1) * max(d.Threads, 1); perSocket > 1 && (d.CPUs < perSocket || d.CPUs%perSocket != 0) {
		return fmt.Errorf("cpus (%d) must be a multiple of cores × threads (%d) — cpus is the total number of virtual CPUs", d.CPUs, perSocket)
	}

	hostCPUs, err := countNumericSet(d.CPUSet)
	if err != nil {
		return fmt.Errorf("cpuset: %w", err)
	}

	if _, err = countNumericSet(d.NodeSet); err != nil {
		return fmt.Errorf("nodeset: %w", err)
	}

	if d.PinVCPUs && hostCPUs != d.CPUs {
		return fmt.Errorf("pin_vcpus needs exactly one host CPU per virtual CPU: cpuset has %d and cpus is %d", hostCPUs, d.CPUs)
	}

	return nil
}

// countNumericSet counts the members of a list such as "0-3,8". An empty value
// has none.
func countNumericSet(value string) (int, error) {
	if value == "" {
		return 0, nil
	}

	members := map[int]bool{}

	for _, part := range strings.Split(value, ",") {
		from, to, isRange := strings.Cut(part, "-")
		if !isRange {
			to = from
		}

		first, firstErr := strconv.Atoi(from)
		last, lastErr := strconv.Atoi(to)

		if firstErr != nil || lastErr != nil || first < 0 || last < first || last > 8191 {
			return 0, fmt.Errorf("%q is not a list of numbers and ranges such as 0-3,8", value)
		}

		for n := first; n <= last; n++ {
			members[n] = true
		}
	}

	return len(members), nil
}

// validateIOType checks a disk I/O backend name.
func validateIOType(field, value string) error {
	switch value {
	case "", "NATIVE", "THREADS", "IO_URING":
		return nil
	default:
		return fmt.Errorf("%s must be THREADS, NATIVE or IO_URING, got %q", field, value)
	}
}

// validateAddressing checks the static address settings.
func (d *Data) validateAddressing() error {
	for i, value := range d.Nameservers {
		if _, err := netip.ParseAddr(value); err != nil {
			return fmt.Errorf("nameservers[%d]: %q is not an IP address", i, value)
		}
	}

	if d.IPPool == "" {
		if d.Gateway != "" || len(d.Nameservers) > 0 {
			return errors.New("gateway and nameservers only apply together with ip_pool — with DHCP, the DHCP server provides them")
		}

		return nil
	}

	pool, err := parseIPPool(d.IPPool)
	if err != nil {
		return fmt.Errorf("ip_pool: %w", err)
	}

	gateway, err := netip.ParseAddr(d.Gateway)
	if err != nil {
		return fmt.Errorf("gateway is required with ip_pool and must be an IP address, got %q", d.Gateway)
	}

	if !pool.subnet.Contains(gateway) {
		return fmt.Errorf("gateway %s is outside the subnet of ip_pool (%s)", gateway, pool.subnet)
	}

	return nil
}

func (d *Data) validateMemory() error {
	if d.Memory < 0 {
		return fmt.Errorf("memory must be >= 0, got %d", d.Memory)
	}
	if d.Memory != 0 && d.Memory < MinMemoryMiB {
		return fmt.Errorf("memory must be >= %d MiB when set, got %d", MinMemoryMiB, d.Memory)
	}
	if d.Memory > MaxMemoryMiB {
		return fmt.Errorf("memory must be <= %d MiB, got %d", MaxMemoryMiB, d.Memory)
	}

	// `min_memory` is the soft floor for memory ballooning. See
	// docs/sizing.md. TrueNAS rejects min_memory > memory at vm.create
	// time, but catching it here points at the MachineClass field rather
	// than handing the operator a libvirt stack trace four steps later.
	if d.MinMemory < 0 {
		return fmt.Errorf("min_memory must be >= 0, got %d", d.MinMemory)
	}
	if d.MinMemory != 0 && d.MinMemory < MinMemoryMiB {
		return fmt.Errorf("min_memory must be >= %d MiB when set, got %d", MinMemoryMiB, d.MinMemory)
	}
	if d.MinMemory > d.Memory {
		return fmt.Errorf("min_memory (%d MiB) must be <= memory (%d MiB). min_memory is the soft floor (reserved at vm.start); memory is the ceiling the guest can balloon up to. To fix: either RAISE memory to >= %d in the MachineClass (current ceiling too low for the requested floor), or LOWER min_memory to <= %d (current floor too high for the requested ceiling). Typical workers: memory=8192, min_memory=2048. Typical control planes: memory=4096, min_memory=2048",
			d.MinMemory, d.Memory, d.MinMemory, d.Memory)
	}
	return nil
}

func (d *Data) validateRootAndStorageDisk() error {
	if d.DiskSize < 0 {
		return fmt.Errorf("disk_size must be >= 0, got %d", d.DiskSize)
	}
	if d.DiskSize != 0 && d.DiskSize < MinRootDiskSizeGiB {
		return fmt.Errorf("disk_size must be >= %d GiB — control-plane nodes need room for the Talos image plus kube-* and etcd image pulls during bootstrap (got %d)", MinRootDiskSizeGiB, d.DiskSize)
	}
	if d.DiskSize > MaxDiskSizeGiB {
		return fmt.Errorf("disk_size must be <= %d GiB, got %d", MaxDiskSizeGiB, d.DiskSize)
	}
	if err := validateIOType("disk_iotype", d.DiskIOType); err != nil {
		return err
	}
	if d.StorageDiskSize < 0 {
		return fmt.Errorf("storage_disk_size must be >= 0, got %d", d.StorageDiskSize)
	}
	if d.StorageDiskSize > 0 && d.StorageDiskSize < MinDiskSizeGiB {
		return fmt.Errorf("storage_disk_size must be >= %d GiB when set, got %d", MinDiskSizeGiB, d.StorageDiskSize)
	}
	if d.StorageDiskSize > MaxDiskSizeGiB {
		return fmt.Errorf("storage_disk_size must be <= %d GiB, got %d", MaxDiskSizeGiB, d.StorageDiskSize)
	}
	return nil
}

func (d *Data) validatePathNames() error {
	if err := validateSafeName("pool", d.Pool); err != nil {
		return err
	}
	if err := validateSafeName("iso_pool", d.ISOPool); err != nil {
		return err
	}
	if err := validateSafeName("network_interface", d.NetworkInterface); err != nil {
		return err
	}
	if err := validateDatasetPrefixSegments("vm_dataset", d.VMDataset, true); err != nil {
		return err
	}
	if err := validateDatasetPrefixSegments("iso_dataset", d.ISODataset, true); err != nil {
		return err
	}
	return validateDatasetPrefixSegments("dataset_prefix", d.DatasetPrefix, true)
}

// validateDatasetPrefixSegments splits prefix on '/' and validates each
// segment via validateSafeName. When rejectEmptySegments is true (the
// MachineClass-root form), an empty segment is an error pointing at the
// position. When false (the per-additional-disk form), empty segments are
// silently skipped — additional disks may inherit a parent prefix with a
// trailing slash from operator-typed config and the historical behavior
// was lenient on this. Centralizing both rules here makes the divergence
// explicit and easy to converge in the future.
func validateDatasetPrefixSegments(fieldLabel, prefix string, rejectEmptySegments bool) error {
	if prefix == "" {
		return nil
	}
	for i, seg := range strings.Split(prefix, "/") {
		if seg == "" {
			if rejectEmptySegments {
				return fmt.Errorf("%s has empty segment at position %d — use 'a/b' not 'a//b' or '/a/b'", fieldLabel, i)
			}
			continue
		}
		if err := validateSafeName(fmt.Sprintf("%s segment %d (%q)", fieldLabel, i, seg), seg); err != nil {
			return err
		}
	}
	return nil
}

func (d *Data) validateAdditionalDisks() error {
	if len(d.AdditionalDisks) > 16 {
		return fmt.Errorf("additional_disks: maximum 16 additional disks allowed, got %d", len(d.AdditionalDisks))
	}

	seenVolumeNames := make(map[string]int, len(d.AdditionalDisks))
	for i, disk := range d.AdditionalDisks {
		if err := validateOneAdditionalDisk(i, disk, seenVolumeNames); err != nil {
			return err
		}
	}
	return nil
}

func validateOneAdditionalDisk(i int, disk AdditionalDisk, seenVolumeNames map[string]int) error {
	if disk.Size < MinDiskSizeGiB {
		return fmt.Errorf("additional_disks[%d]: size must be >= %d GiB, got %d", i, MinDiskSizeGiB, disk.Size)
	}
	if disk.Size > MaxDiskSizeGiB {
		return fmt.Errorf("additional_disks[%d]: size must be <= %d GiB, got %d", i, MaxDiskSizeGiB, disk.Size)
	}
	if disk.Pool != "" {
		if err := validateSafeName(fmt.Sprintf("additional_disks[%d].pool", i), disk.Pool); err != nil {
			return err
		}
	}
	if err := validateDatasetPrefixSegments(fmt.Sprintf("additional_disks[%d].dataset", i), disk.Dataset, true); err != nil {
		return err
	}
	if err := validateDatasetPrefixSegments(fmt.Sprintf("additional_disks[%d].dataset_prefix", i), disk.DatasetPrefix, false); err != nil {
		return err
	}
	if disk.Name != "" {
		if err := validateSafeName(fmt.Sprintf("additional_disks[%d].name", i), disk.Name); err != nil {
			return err
		}
		if prev, dup := seenVolumeNames[disk.Name]; dup {
			return fmt.Errorf("additional_disks[%d].name %q collides with additional_disks[%d].name — each volume name must be unique because it becomes the mount path at /var/mnt/<name>", i, disk.Name, prev)
		}
		seenVolumeNames[disk.Name] = i
	}
	if disk.Filesystem != "" && disk.Filesystem != "xfs" && disk.Filesystem != "ext4" {
		return fmt.Errorf("additional_disks[%d].filesystem must be \"xfs\" or \"ext4\", got %q", i, disk.Filesystem)
	}
	return validateIOType(fmt.Sprintf("additional_disks[%d].iotype", i), disk.IOType)
}

func (d *Data) validateAdditionalNICs() error {
	if len(d.AdditionalNICs) > MaxAdditionalNICs {
		return fmt.Errorf("additional_nics: at most %d NICs supported (got %d) — caps prevent operator-input DoS on the ConfigPatchRequest resource size", MaxAdditionalNICs, len(d.AdditionalNICs))
	}

	seen := make(map[string]bool, len(d.AdditionalNICs)+1)
	if d.NetworkInterface != "" {
		seen[d.NetworkInterface] = true
	}

	for i, nic := range d.AdditionalNICs {
		if err := validateOneAdditionalNIC(i, nic, seen); err != nil {
			return err
		}
	}
	return nil
}

func validateOneAdditionalNIC(i int, nic AdditionalNIC, seen map[string]bool) error {
	if nic.NetworkInterface == "" {
		return fmt.Errorf("additional_nics[%d]: network_interface is required", i)
	}
	if err := validateSafeName(fmt.Sprintf("additional_nics[%d].network_interface", i), nic.NetworkInterface); err != nil {
		return err
	}
	if seen[nic.NetworkInterface] {
		return fmt.Errorf("additional_nics[%d]: duplicate network_interface %q — each NIC must use a different interface", i, nic.NetworkInterface)
	}
	seen[nic.NetworkInterface] = true

	if nic.Type != "" && nic.Type != "VIRTIO" && nic.Type != "E1000" {
		return fmt.Errorf("additional_nics[%d]: type must be VIRTIO or E1000, got %q", i, nic.Type)
	}
	if nic.MTU != 0 && (nic.MTU < 576 || nic.MTU > 9216) {
		return fmt.Errorf("additional_nics[%d]: mtu must be between 576 and 9216, got %d", i, nic.MTU)
	}
	if nic.IPPool != "" {
		if nic.DHCP != nil && *nic.DHCP {
			return fmt.Errorf("additional_nics[%d]: ip_pool and dhcp: true cannot be combined", i)
		}
		if _, err := parseIPPool(nic.IPPool); err != nil {
			return fmt.Errorf("additional_nics[%d].ip_pool: %w", i, err)
		}
	}
	return nil
}
