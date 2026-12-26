package provisioner

import (
	"errors"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/controller"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/client"
	"github.com/bearbinary/omni-infra-provider-truenas/internal/resources/meta"
)

const fullData = `
cpus: 4
cores: 2
memory: 4096
tpm: true
cpuset: 0-3
pin_vcpus: true
disk_iotype: IO_URING
ip_pool: 192.168.1.50-192.168.1.52/24
gateway: 192.168.1.1
nameservers: [1.1.1.1]
pci_devices: ["0000:01:00", "0000:02:00"]
pci_devices_per_machine: 1
usb_devices: ["10c4:ea60"]
storage_disk_size: 100
additional_nics:
  - network_interface: br1
    ip_pool: 10.20.0.50-10.20.0.60/24
`

func hostWithDevices(t *testing.T) *fakeTrueNAS {
	host := newFakeTrueNAS(t)
	free := map[string]any{"available": true}

	host.pci = map[string]any{"pci_0000_01_00_0": free, "pci_0000_01_00_1": free, "pci_0000_02_00_0": free}
	host.usb = map[string]any{"usb_1_2": map[string]any{
		"available": true, "capability": map[string]any{"vendor_id": "0x10c4", "product_id": "0xea60"},
	}}

	return host
}

func requireRequeue(t *testing.T, err error) {
	t.Helper()

	var requeue *controller.RequeueError

	require.ErrorAs(t, err, &requeue)
	require.NoError(t, requeue.Err())
}

func TestCreateVM_WithEverything(t *testing.T) {
	t.Parallel()

	host := hostWithDevices(t)
	st := newTestState()
	p := host.provisioner(WithMachineState(st))
	r := newTestRequest("home-workers-abc", "v1.14.0", "home-workers", fullData)

	_, err := allocate(t, p, st, r)
	require.NoError(t, err)
	requireRequeue(t, p.stepCreateVM(t.Context(), testLogger(), r.Context))

	vm := host.onlyVM()
	assert.Equal(t, "RUNNING", vm.Status.State)
	assert.Equal(t, omniVMDescription("home-workers-abc"), vm.Description, "the incomplete marker must be gone")

	created := host.requests[vm.Name]
	assert.EqualValues(t, 2, created["vcpus"], "vcpus is the number of sockets: 4 CPUs / 2 cores")
	assert.EqualValues(t, 2, created["cores"])
	assert.NotContains(t, created, "threads")
	assert.Equal(t, "0-3", created["cpuset"])
	assert.Equal(t, true, created["pin_vcpus"])
	assert.Equal(t, true, created["trusted_platform_module"])
	assert.Contains(t, created["description"], vmSetupIncomplete)

	attached := map[string][]client.Device{}
	for _, d := range host.devicesOf(vm.ID) {
		dtype := d.Attributes["dtype"].(string)
		attached[dtype] = append(attached[dtype], d)
	}

	require.Len(t, attached["DISK"], 2)
	assert.Equal(t, "IO_URING", attached["DISK"][0].Attributes["iotype"])
	assert.Equal(t, "IO_URING", attached["DISK"][1].Attributes["iotype"])

	require.Len(t, attached["PCI"], 2)
	assert.Equal(t, "pci_0000_01_00_0", attached["PCI"][0].Attributes["pptdev"])
	assert.Equal(t, "pci_0000_01_00_1", attached["PCI"][1].Attributes["pptdev"])

	require.Len(t, attached["USB"], 1)
	require.Len(t, attached["NIC"], 2)

	require.Len(t, attached["CDROM"], 2)
	assert.Equal(t, client.TalosCDROMOrder, attached["CDROM"][0].Order)
	assert.Equal(t, client.SeedCDROMOrder, attached["CDROM"][1].Order)

	seed := "tank/omni-vms/home-workers-abc" + client.SeedDatasetSuffix
	assert.Equal(t, "/mnt/"+seed+"/cidata.iso", attached["CDROM"][1].Attributes["path"])
	assert.Equal(t, "home-workers-abc", host.datasets[seed]["org.omni:request-id"])

	image := string(host.files["/mnt/"+seed+"/cidata.iso"])
	assert.Contains(t, image, "192.168.1.50/24")
	assert.Contains(t, image, "gateway4: 192.168.1.1")
	assert.Contains(t, image, "1.1.1.1")
	assert.Contains(t, image, attached["NIC"][0].Attributes["mac"])

	state := r.State.TypedSpec().Value
	assert.EqualValues(t, vm.ID, state.VmId)
	assert.Equal(t, vm.UUID, state.Uuid)
	assert.Contains(t, state.AdditionalZvolPaths, seed, "deprovision deletes what the state lists")

	nics := r.patches.patches[patchName("nic-interfaces", "home-workers-abc")]
	assert.Contains(t, nics, "10.20.0.50/24")

	longhorn := r.patches.patches[patchName("longhorn-ops", "home-workers-abc")]
	assert.Contains(t, longhorn, "iscsi_tcp")
	assert.NotContains(t, longhorn, "kubelet", "Talos 1.14 rejects it")
	assert.Contains(t, r.patches.patches[patchName("advertised-subnets", "home-workers-abc")], "KubeNodeConfig")

	// A second machine gets the next address and the other card, but the only
	// USB device is taken.
	second := newTestRequest("home-workers-def", "v1.14.0", "home-workers", fullData)

	_, err = allocate(t, p, st, second)
	require.NoError(t, err)
	require.ErrorContains(t, p.stepCreateVM(t.Context(), testLogger(), second.Context), "10c4:ea60 is attached to VM")
	assert.Len(t, host.vms, 1, "nothing is created when a host device is missing")
}

// Whatever fails while the devices are being attached, the next attempt must
// end with one complete VM.
func TestCreateVM_FailedSetupStartsOver(t *testing.T) {
	t.Parallel()

	failures := map[string]func(*fakeTrueNAS, *testRequest) func(){
		"network settings upload": func(host *fakeTrueNAS, _ *testRequest) func() {
			host.fail["upload"] = errors.New("boom")

			return func() { delete(host.fail, "upload") }
		},
		"config patch": func(_ *fakeTrueNAS, r *testRequest) func() {
			r.patches.fail = errors.New("boom")

			return func() { r.patches.fail = nil }
		},
	}

	for _, method := range []string{
		"vm.device.create:CDROM", "vm.device.create:DISK", "vm.device.create:NIC", "vm.device.create:PCI", "vm.device.create:USB", "vm.update",
	} {
		failures[method] = func(host *fakeTrueNAS, _ *testRequest) func() {
			host.fail[method] = errors.New("boom")

			return func() { delete(host.fail, method) }
		}
	}

	for name, breakIt := range failures {
		for _, deleteFails := range []bool{false, true} {
			t.Run(name+map[bool]string{true: " and delete", false: ""}[deleteFails], func(t *testing.T) {
				t.Parallel()

				host := hostWithDevices(t)
				st := newTestState()
				p := host.provisioner(WithMachineState(st))
				r := newTestRequest("home-workers-abc", "v1.14.0", "home-workers", fullData)

				_, err := allocate(t, p, st, r)
				require.NoError(t, err)

				stored := proto.Clone(r.State.TypedSpec().Value)
				repair := breakIt(host, r)

				if deleteFails {
					host.fail["vm.delete"] = errors.New("busy")
				}

				require.ErrorContains(t, p.stepCreateVM(t.Context(), testLogger(), r.Context), "boom")
				assert.Zero(t, host.called("vm.start"), "an incomplete VM must never start")

				if deleteFails {
					assert.True(t, isIncompleteVM(new(host.onlyVM())))
				} else {
					assert.Empty(t, host.vms)
				}

				// Omni drops the state of a failed step.
				proto.Reset(r.State.TypedSpec().Value)
				proto.Merge(r.State.TypedSpec().Value, stored)

				repair()
				delete(host.fail, "vm.delete")

				requireRequeue(t, p.stepCreateVM(t.Context(), testLogger(), r.Context))

				vm := host.onlyVM()
				assert.Equal(t, "RUNNING", vm.Status.State)
				assert.False(t, isIncompleteVM(&vm))
				assert.Len(t, host.devicesOf(vm.ID), 9, "2 CDROMs, 2 disks, 2 NICs, 2 PCI functions, 1 USB device")
			})
		}
	}
}

func TestCreateVM_AdoptsACompleteVM(t *testing.T) {
	t.Parallel()

	host := newFakeTrueNAS(t)
	p := host.provisioner()
	r := newTestRequest("m1", "v1.13.0", "home-workers", `{cpus: 2, memory: 2048}`)

	// The VM is complete but does not start, so Omni never stores its ID.
	host.fail["vm.start"] = errors.New("boom")
	require.ErrorContains(t, p.stepCreateVM(t.Context(), testLogger(), r.Context), "boom")

	vm := host.onlyVM()
	state := r.State.TypedSpec().Value
	state.VmId, state.Uuid, state.ZvolPath = 0, "", ""

	delete(host.fail, "vm.start")
	requireRequeue(t, p.stepCreateVM(t.Context(), testLogger(), r.Context))

	assert.Equal(t, vm.ID, host.onlyVM().ID, "the VM is used, not replaced")
	assert.EqualValues(t, vm.ID, state.VmId)
	assert.Equal(t, vm.UUID, state.Uuid)
	assert.Equal(t, vm.UUID, r.MachineRequestStatus.TypedSpec().Value.Id, "Omni matches the node by this UUID")
}

func TestCreateVM_PassthroughNeedsIOMMU(t *testing.T) {
	t.Parallel()

	host := hostWithDevices(t)
	host.iommu = false

	r := newTestRequest("m1", "v1.13.0", "", `{cpus: 2, memory: 2048, pci_devices: ["0000:01:00"]}`)

	require.ErrorContains(t, host.provisioner().stepCreateVM(t.Context(), testLogger(), r.Context), "IOMMU")
	assert.Empty(t, host.vms)
}

func TestCreateVM_StaticAddressMustBeReserved(t *testing.T) {
	t.Parallel()

	host := newFakeTrueNAS(t)
	r := newTestRequest("m1", "v1.13.0", "", ipPoolData)

	require.ErrorContains(t, host.provisioner().stepCreateVM(t.Context(), testLogger(), r.Context), "no address was reserved")
	assert.Empty(t, host.vms)
}

func TestDeprovision_MachineThatNeverFinished(t *testing.T) {
	t.Parallel()

	host := newFakeTrueNAS(t)
	st := newTestState()
	p := host.provisioner(WithMachineState(st))
	r := newTestRequest("m1", "v1.13.0", "", ipPoolData+"storage_disk_size: 100\n")

	_, err := allocate(t, p, st, r)
	require.NoError(t, err)

	host.fail["vm.start"] = errors.New("boom")
	require.Error(t, p.stepCreateVM(t.Context(), testLogger(), r.Context))
	require.Len(t, host.vms, 1)

	// Somebody else's things with similar names.
	host.vms[1] = client.VM{ID: 1, Name: "omni_truenas_m10", Description: omniVMDescription("m10")}
	host.datasets["tank/omni-vms/m10"] = map[string]string{"org.omni:managed": "true", "org.omni:request-id": "m10"}
	host.volumes["tank/omni-vms/m10"] = 1 << 30

	// All Omni knows is the request: the state of the failed step was dropped.
	require.NoError(t, p.Deprovision(t.Context(), testLogger(), newTestMachine("m1"), r.request))

	assert.Equal(t, "omni_truenas_m10", host.onlyVM().Name)
	assert.NotContains(t, host.datasets, "tank/omni-vms/m1")
	assert.NotContains(t, host.datasets, "tank/omni-vms/m1-disk-1")
	assert.NotContains(t, host.datasets, "tank/omni-vms/m1"+client.SeedDatasetSuffix)
	assert.Contains(t, host.datasets, "tank/omni-vms/m10")
}

func TestDeprovision_LeavesForeignVMAlone(t *testing.T) {
	t.Parallel()

	for name, description := range map[string]string{
		"not managed":     "my own VM",
		"another request": omniVMDescription("m2"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			host := newFakeTrueNAS(t)
			host.vms[1] = client.VM{ID: 1, Name: meta.BuildVMName(meta.ProviderID, "m1"), Description: description}

			require.NoError(t, host.provisioner().Deprovision(t.Context(), testLogger(), newTestMachine("m1"), newTestRequest("m1", "", "", "").request))
			assert.Len(t, host.vms, 1)
		})
	}
}

func TestDeprovision_WithoutGracefulTimeoutStopsAtOnce(t *testing.T) {
	t.Parallel()

	host := newFakeTrueNAS(t)
	host.vms[1] = client.VM{ID: 1, Name: "vm", Description: omniVMDescription("m1"), Status: client.VMStatus{State: "RUNNING"}}

	p := host.provisioner()
	p.config.GracefulShutdownTimeout = 0

	machine := newTestMachine("m1")
	machine.TypedSpec().Value.VmId = 1
	machine.TypedSpec().Value.ZvolPath = "tank/omni-vms/m1"

	start := time.Now()

	require.NoError(t, p.Deprovision(t.Context(), testLogger(), machine, newTestRequest("m1", "", "", "").request))
	assert.Less(t, time.Since(start), time.Second)
	assert.Equal(t, 1, host.called("vm.stop"), "only the forced stop")
	assert.Empty(t, host.vms)
}

func TestCreateVM_CustomDatasetsAndISOPool(t *testing.T) {
	t.Parallel()

	host := newFakeTrueNAS(t)
	host.datasets["hdd/isos/talos"] = map[string]string{}
	host.files["/mnt/hdd/isos/talos/"+testImageID+".iso"] = []byte("talos")

	st := newTestState()
	p := host.provisioner(WithMachineState(st))

	customConfig := `
cpus: 2
memory: 4096
disk_size: 40
pool: tank
vm_dataset: vms/omni-vms
iso_pool: hdd
iso_dataset: isos/talos
ip_pool: 192.168.1.50-192.168.1.52/24
gateway: 192.168.1.1
additional_disks:
  - size: 20
    pool: nvme
    dataset: etcd/data
  - size: 30
`
	r := newTestRequest("custom-ds-1", "v1.14.0", "home-workers", customConfig)

	_, err := allocate(t, p, st, r)
	require.NoError(t, err)
	requireRequeue(t, p.stepCreateVM(t.Context(), testLogger(), r.Context))

	// Ancestor and leaf datasets must all be ensured under the pool.
	assert.Contains(t, host.datasets, "tank/vms")
	assert.Contains(t, host.datasets, "tank/vms/omni-vms")
	assert.Contains(t, host.datasets, "nvme/etcd")
	assert.Contains(t, host.datasets, "nvme/etcd/data")

	// Exact zvol and seed paths without forced /omni-vms or /talos-iso suffixes.
	state := r.State.TypedSpec().Value
	assert.Equal(t, "tank/vms/omni-vms/custom-ds-1", state.ZvolPath)
	assert.Contains(t, state.AdditionalZvolPaths, "nvme/etcd/data/custom-ds-1-disk-1")
	assert.Contains(t, state.AdditionalZvolPaths, "tank/vms/omni-vms/custom-ds-1-disk-2")
	assert.Contains(t, state.AdditionalZvolPaths, "tank/vms/omni-vms/custom-ds-1"+client.SeedDatasetSuffix)

	vm := host.onlyVM()
	var cdromPaths []string
	for _, d := range host.devicesOf(vm.ID) {
		if d.Attributes["dtype"] == "CDROM" {
			cdromPaths = append(cdromPaths, d.Attributes["path"].(string))
		}
	}

	assert.Contains(t, cdromPaths, "/mnt/hdd/isos/talos/"+testImageID+".iso")
	assert.Contains(t, cdromPaths, "/mnt/tank/vms/omni-vms/custom-ds-1"+client.SeedDatasetSuffix+"/cidata.iso")
}
