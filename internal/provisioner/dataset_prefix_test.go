package provisioner

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestData_BasePath_NoPrefix(t *testing.T) {
	t.Parallel()
	d := Data{Pool: "default"}
	assert.Equal(t, "default", d.BasePath())
}

func TestData_BasePath_SingleSegment(t *testing.T) {
	t.Parallel()
	d := Data{Pool: "default", DatasetPrefix: "myproject"}
	assert.Equal(t, "default/myproject", d.BasePath())
}

func TestData_BasePath_MultiSegment(t *testing.T) {
	t.Parallel()
	d := Data{Pool: "default", DatasetPrefix: "previewk8/k8"}
	assert.Equal(t, "default/previewk8/k8", d.BasePath())
}

func TestData_BasePath_DeepNesting(t *testing.T) {
	t.Parallel()
	d := Data{Pool: "tank", DatasetPrefix: "org/team/env/cluster"}
	assert.Equal(t, "tank/org/team/env/cluster", d.BasePath())
}

func TestData_BasePath_ZvolPath(t *testing.T) {
	t.Parallel()
	d := Data{Pool: "default", DatasetPrefix: "previewk8/k8"}
	zvolPath := d.BasePath() + "/omni-vms/test-request-123"
	assert.Equal(t, "default/previewk8/k8/omni-vms/test-request-123", zvolPath)
}

func TestData_BasePath_ISOPath(t *testing.T) {
	t.Parallel()
	d := Data{Pool: "default", DatasetPrefix: "previewk8/k8"}
	isoDataset := d.BasePath() + "/talos-iso"
	assert.Equal(t, "default/previewk8/k8/talos-iso", isoDataset)

	isoMountPath := "/mnt/" + isoDataset + "/abc123.iso"
	assert.Equal(t, "/mnt/default/previewk8/k8/talos-iso/abc123.iso", isoMountPath)
}

func TestData_Validate_DatasetPrefix_Valid(t *testing.T) {
	t.Parallel()
	valid := []struct {
		name   string
		prefix string
	}{
		{"single segment", "myproject"},
		{"two segments", "previewk8/k8"},
		{"deep nesting", "org/team/env"},
		{"with hyphens", "my-project/dev-env"},
		{"with underscores", "my_project/dev_env"},
		{"with dots", "v1.0/staging"},
	}

	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			d := Data{Pool: "default", NetworkInterface: "br100", DatasetPrefix: tc.prefix}
			assert.NoError(t, d.Validate())
		})
	}
}

func TestData_Validate_DatasetPrefix_Invalid(t *testing.T) {
	t.Parallel()
	invalid := []struct {
		name   string
		prefix string
		errMsg string
	}{
		{"empty segment", "a//b", "empty segment"},
		{"leading slash", "/a/b", "empty segment"},
		{"trailing slash", "a/b/", "empty segment"},
		{"path traversal", "../etc", "unsafe characters"},
		{"space in segment", "my project/env", "unsafe characters"},
		{"special chars", "pool$(whoami)/env", "unsafe characters"},
		{"leading hyphen segment", "a/-b", "unsafe characters"},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			d := Data{Pool: "default", NetworkInterface: "br100", DatasetPrefix: tc.prefix}
			err := d.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.errMsg)
		})
	}
}

func TestData_Validate_DatasetPrefix_Empty(t *testing.T) {
	t.Parallel()
	// Empty prefix is valid — it means no prefix
	d := Data{Pool: "default", NetworkInterface: "br100", DatasetPrefix: ""}
	assert.NoError(t, d.Validate())
}

func TestData_ApplyDefaults_PrefixPreserved(t *testing.T) {
	t.Parallel()
	cfg := ProviderConfig{DefaultPool: "tank", DefaultNetworkInterface: "br0"}
	d := Data{DatasetPrefix: "previewk8/k8"}
	d.ApplyDefaults(cfg)

	assert.Equal(t, "tank", d.Pool)
	assert.Equal(t, "previewk8/k8", d.DatasetPrefix)
	assert.Equal(t, "tank/previewk8/k8", d.BasePath())
}

func TestData_DifferentPrefixesSamePool(t *testing.T) {
	t.Parallel()
	// Two MachineClasses using the same pool but different prefixes
	staging := Data{Pool: "default", DatasetPrefix: "staging/k8s"}
	prod := Data{Pool: "default", DatasetPrefix: "prod/k8s"}

	assert.Equal(t, "default/staging/k8s", staging.BasePath())
	assert.Equal(t, "default/prod/k8s", prod.BasePath())
	assert.NotEqual(t, staging.BasePath(), prod.BasePath())

	// Zvol paths are fully isolated
	assert.Equal(t, "default/staging/k8s/omni-vms/req-1", staging.BasePath()+"/omni-vms/req-1")
	assert.Equal(t, "default/prod/k8s/omni-vms/req-1", prod.BasePath()+"/omni-vms/req-1")
}

func TestData_CustomVMAndISODatasetPaths(t *testing.T) {
	t.Parallel()

	t.Run("defaults without config", func(t *testing.T) {
		d := Data{Pool: "tank"}
		assert.Equal(t, "tank/omni-vms", d.VMDatasetPath())
		assert.Equal(t, "tank/talos-iso", d.ISODatasetPath())
		assert.Equal(t, "tank", d.EffectiveISOPool())
		assert.Equal(t, "tank/omni-vms", d.DiskDatasetPath(AdditionalDisk{Size: 20}))
	})

	t.Run("exact single-segment dataset paths", func(t *testing.T) {
		d := Data{Pool: "tank", VMDataset: "vms", ISODataset: "isos"}
		assert.Equal(t, "tank/vms", d.VMDatasetPath())
		assert.Equal(t, "tank/isos", d.ISODatasetPath())
		assert.Equal(t, "tank/vms", d.DiskDatasetPath(AdditionalDisk{Size: 20}))
	})

	t.Run("exact nested dataset paths", func(t *testing.T) {
		d := Data{Pool: "tank", VMDataset: "vms/omni-vms", ISODataset: "isos/talos"}
		assert.Equal(t, "tank/vms/omni-vms", d.VMDatasetPath())
		assert.Equal(t, "tank/isos/talos", d.ISODatasetPath())
	})

	t.Run("separate ISO pool", func(t *testing.T) {
		d := Data{Pool: "nvme", VMDataset: "vms", ISOPool: "hdd", ISODataset: "isos/talos"}
		assert.Equal(t, "nvme/vms", d.VMDatasetPath())
		assert.Equal(t, "hdd", d.EffectiveISOPool())
		assert.Equal(t, "hdd/isos/talos", d.ISODatasetPath())
	})

	t.Run("separate ISO pool with default iso_dataset", func(t *testing.T) {
		d := Data{Pool: "nvme", ISOPool: "hdd"}
		assert.Equal(t, "hdd/talos-iso", d.ISODatasetPath())
	})

	t.Run("deprecated dataset_prefix backwards compatibility", func(t *testing.T) {
		d := Data{Pool: "default", DatasetPrefix: "previewk8/k8"}
		assert.Equal(t, "default/previewk8/k8/omni-vms", d.VMDatasetPath())
		assert.Equal(t, "default/previewk8/k8/talos-iso", d.ISODatasetPath())
		assert.Equal(t, "default/previewk8/k8/omni-vms", d.DiskDatasetPath(AdditionalDisk{Size: 20}))
	})

	t.Run("explicit vm_dataset and iso_dataset override dataset_prefix", func(t *testing.T) {
		d := Data{Pool: "default", DatasetPrefix: "legacy", VMDataset: "vms", ISODataset: "isos"}
		assert.Equal(t, "default/vms", d.VMDatasetPath())
		assert.Equal(t, "default/isos", d.ISODatasetPath())
	})

	t.Run("additional disk dataset precedence", func(t *testing.T) {
		d := Data{Pool: "nvme", VMDataset: "vms/k8s"}
		// Inherits vm_dataset on primary pool
		assert.Equal(t, "nvme/vms/k8s", d.DiskDatasetPath(AdditionalDisk{Size: 20}))
		// Inherits vm_dataset on alternate pool
		assert.Equal(t, "hdd/vms/k8s", d.DiskDatasetPath(AdditionalDisk{Size: 20, Pool: "hdd"}))
		// Exact disk dataset overrides vm_dataset
		assert.Equal(t, "hdd/longhorn", d.DiskDatasetPath(AdditionalDisk{Size: 20, Pool: "hdd", Dataset: "longhorn"}))
		assert.Equal(t, "nvme/etcd/data", d.DiskDatasetPath(AdditionalDisk{Size: 20, Dataset: "etcd/data"}))
		// Deprecated disk dataset_prefix still appends /omni-vms
		assert.Equal(t, "hdd/legacy/omni-vms", d.DiskDatasetPath(AdditionalDisk{Size: 20, Pool: "hdd", DatasetPrefix: "legacy"}))
	})
}

func TestData_ApplyDefaults_DatasetDefaults(t *testing.T) {
	t.Parallel()

	cfg := ProviderConfig{
		DefaultPool:             "tank",
		DefaultVMDataset:        "vms/omni-vms",
		DefaultISOPool:          "hdd",
		DefaultISODataset:       "isos/talos",
		DefaultNetworkInterface: "br0",
	}

	t.Run("applies provider dataset defaults when unset", func(t *testing.T) {
		var d Data
		d.ApplyDefaults(cfg)

		assert.Equal(t, "tank", d.Pool)
		assert.Equal(t, "vms/omni-vms", d.VMDataset)
		assert.Equal(t, "hdd", d.ISOPool)
		assert.Equal(t, "isos/talos", d.ISODataset)
		assert.Equal(t, "tank/vms/omni-vms", d.VMDatasetPath())
		assert.Equal(t, "hdd/isos/talos", d.ISODatasetPath())
	})

	t.Run("MachineClass overrides win over provider defaults", func(t *testing.T) {
		d := Data{
			Pool:       "nvme",
			VMDataset:  "vms",
			ISOPool:    "fast-iso",
			ISODataset: "custom-isos",
		}
		d.ApplyDefaults(cfg)

		assert.Equal(t, "nvme/vms", d.VMDatasetPath())
		assert.Equal(t, "fast-iso/custom-isos", d.ISODatasetPath())
	})

	t.Run("legacy dataset_prefix is not overwritten by provider defaults", func(t *testing.T) {
		d := Data{DatasetPrefix: "previewk8"}
		d.ApplyDefaults(cfg)

		assert.Empty(t, d.VMDataset)
		assert.Empty(t, d.ISODataset)
		assert.Equal(t, "tank/previewk8/omni-vms", d.VMDatasetPath())
		assert.Equal(t, "hdd/previewk8/talos-iso", d.ISODatasetPath())
	})
}

func TestData_Validate_CustomDatasets(t *testing.T) {
	t.Parallel()

	valid := []Data{
		{Pool: "tank", NetworkInterface: "br0", VMDataset: "vms", ISODataset: "isos"},
		{Pool: "tank", NetworkInterface: "br0", VMDataset: "vms/omni-vms", ISOPool: "hdd", ISODataset: "isos/talos"},
		{Pool: "tank", NetworkInterface: "br0", VMDataset: "v", ISODataset: "i"},
		{Pool: "tank", NetworkInterface: "br0", AdditionalDisks: []AdditionalDisk{{Size: 10, Dataset: "etcd/data"}}},
	}

	for _, d := range valid {
		assert.NoError(t, d.Validate())
	}

	invalid := []struct {
		name   string
		data   Data
		errMsg string
	}{
		{"vm_dataset leading slash", Data{Pool: "tank", VMDataset: "/vms"}, "empty segment"},
		{"vm_dataset trailing slash", Data{Pool: "tank", VMDataset: "vms/"}, "empty segment"},
		{"vm_dataset double slash", Data{Pool: "tank", VMDataset: "vms//omni"}, "empty segment"},
		{"vm_dataset traversal", Data{Pool: "tank", VMDataset: "../etc"}, "unsafe characters"},
		{"iso_dataset traversal", Data{Pool: "tank", ISODataset: "isos/../root"}, "unsafe characters"},
		{"iso_pool with slash", Data{Pool: "tank", ISOPool: "hdd/isos"}, "unsafe characters"},
		{"additional disk dataset invalid", Data{Pool: "tank", AdditionalDisks: []AdditionalDisk{{Size: 10, Dataset: "a//b"}}}, "empty segment"},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.data.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.errMsg)
		})
	}
}
