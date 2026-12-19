package provisioner

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidate_PlacementAndAddressing(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, err string
		change    func(*Data)
	}{
		{name: "nothing set", change: func(*Data) {}},
		{name: "topology", change: func(d *Data) { d.Cores, d.Threads = 2, 2 }},
		{name: "topology that does not add up", change: func(d *Data) { d.Cores = 3 }, err: "multiple of cores × threads (3)"},
		{name: "topology larger than cpus", change: func(d *Data) { d.Cores, d.Threads = 4, 2 }, err: "multiple of cores × threads (8)"},
		{name: "negative cores", change: func(d *Data) { d.Cores = -1 }, err: "cores and threads"},
		{name: "huge topology", change: func(d *Data) { d.Cores, d.Threads = 1<<40, 1<<40 }, err: "cores and threads"},
		{name: "cpuset", change: func(d *Data) { d.CPUSet, d.NodeSet = "0-3,8", "0" }},
		{name: "bad cpuset", change: func(d *Data) { d.CPUSet = "0-" }, err: "cpuset"},
		{name: "reversed cpuset", change: func(d *Data) { d.CPUSet = "3-0" }, err: "cpuset"},
		{name: "huge cpuset", change: func(d *Data) { d.CPUSet = "0-99999999999" }, err: "cpuset"},
		{name: "bad nodeset", change: func(d *Data) { d.NodeSet = "node0" }, err: "nodeset"},
		{name: "pinning", change: func(d *Data) { d.CPUSet, d.PinVCPUs = "0-1,4-5", true }},
		{name: "pinning counts a CPU once", change: func(d *Data) { d.CPUSet, d.PinVCPUs = "0-1,1-2", true }, err: "cpuset has 3 and cpus is 4"},
		{name: "pinning without cpuset", change: func(d *Data) { d.PinVCPUs = true }, err: "cpuset has 0"},
		{name: "disk I/O type", change: func(d *Data) { d.DiskIOType = "IO_URING" }},
		{name: "bad disk I/O type", change: func(d *Data) { d.DiskIOType = "io_uring" }, err: "disk_iotype"},
		{
			name: "bad I/O type of a data disk", err: "additional_disks[0].iotype",
			change: func(d *Data) { d.AdditionalDisks = []AdditionalDisk{{Size: 10, IOType: "FAST"}} },
		},
		{name: "static address", change: func(d *Data) { d.IPPool, d.Gateway = "10.0.0.10-10.0.0.20/24", "10.0.0.1" }},
		{name: "static address without gateway", change: func(d *Data) { d.IPPool = "10.0.0.10-10.0.0.20/24" }, err: "gateway is required"},
		{name: "gateway elsewhere", change: func(d *Data) { d.IPPool, d.Gateway = "10.0.0.10-10.0.0.20/24", "10.0.1.1" }, err: "outside the subnet"},
		{name: "gateway with DHCP", change: func(d *Data) { d.Gateway = "10.0.0.1" }, err: "only apply together with ip_pool"},
		{name: "nameservers with DHCP", change: func(d *Data) { d.Nameservers = []string{"1.1.1.1"} }, err: "only apply together with ip_pool"},
		{
			name: "bad nameserver", err: "nameservers[1]",
			change: func(d *Data) {
				d.IPPool, d.Gateway, d.Nameservers = "10.0.0.0/24", "10.0.0.1", []string{"1.1.1.1", "dns.example.com"}
			},
		},
		{
			name: "static address on another NIC", change: func(d *Data) {
				d.AdditionalNICs = []AdditionalNIC{{NetworkInterface: "br1", IPPool: "10.0.0.0/24"}}
			},
		},
		{
			name: "static address and DHCP", err: "cannot be combined", change: func(d *Data) {
				d.AdditionalNICs = []AdditionalNIC{{NetworkInterface: "br1", IPPool: "10.0.0.0/24", DHCP: boolPtr(true)}}
			},
		},
		{
			name: "bad pool on another NIC", err: "additional_nics[0].ip_pool", change: func(d *Data) {
				d.AdditionalNICs = []AdditionalNIC{{NetworkInterface: "br1", IPPool: "10.0.0.7/24"}}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			data := Data{Pool: "tank", NetworkInterface: "br0", CPUs: 4, Memory: 4096, DiskSize: 40, BootMethod: "UEFI", Architecture: "amd64"}
			tt.change(&data)

			err := data.Validate()
			if tt.err == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.err)
			}
		})
	}
}

func TestSockets(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct{ cpus, cores, threads, want int }{
		{cpus: 4, want: 4},
		{cpus: 4, cores: 4, want: 1},
		{cpus: 8, cores: 2, threads: 2, want: 2},
	} {
		assert.Equal(t, tt.want, (&Data{CPUs: tt.cpus, Cores: tt.cores, Threads: tt.threads}).sockets())
	}
}

func TestApplyDefaults_DiskIOTypeReachesEveryDisk(t *testing.T) {
	t.Parallel()

	data := Data{
		DiskIOType: "IO_URING", StorageDiskSize: 100,
		AdditionalDisks: []AdditionalDisk{{Size: 10}, {Size: 10, IOType: "NATIVE"}},
	}
	data.ApplyDefaults(ProviderConfig{})

	types := make([]string, 0, len(data.AdditionalDisks))
	for _, disk := range data.AdditionalDisks {
		types = append(types, disk.IOType)
	}

	assert.ElementsMatch(t, []string{"IO_URING", "IO_URING", "NATIVE"}, types)
}

func TestSelectableExtensions(t *testing.T) {
	// Cannot parallel — t.Setenv
	t.Setenv("ALLOW_UNSIGNED_EXTENSIONS", "")

	names := SelectableExtensions()
	assert.True(t, slices.IsSorted(names))
	assert.Contains(t, names, "siderolabs/nvidia-open-gpu-kernel-modules-production")
	assert.NotContains(t, names, "siderolabs/qemu-guest-agent", "every VM has it")
	assert.NotContains(t, names, "siderolabs/rtl8169-firmware", "the Image Factory does not know it")
	require.NoError(t, validateExtensions(names))
	require.NoError(t, validateExtensions([]string{"siderolabs/rtl8169-firmware"}), "existing machine classes keep working")

	for name := range formerExtensions {
		assert.NotContains(t, allowedExtensions, name)
	}

	t.Setenv("ALLOW_UNSIGNED_EXTENSIONS", "true")
	assert.Nil(t, SelectableExtensions(), "any name is allowed, so there is no list to choose from")
}
