package provisioner

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blankValues are the ways a field without a value can arrive. Omni sends .nan
// for a blank number.
var blankValues = []string{".nan", ".NaN", ".NAN", "null", "~", "", `""`, `"  "`}

func loadTestData(providerData string) (Data, error) {
	p := &Provisioner{config: ProviderConfig{DefaultPool: "tank", DefaultNetworkInterface: "br0"}}

	return p.loadData(newTestRequest("request-1", "v1.14.6", "", providerData).Context)
}

// assertSameConfig checks that two configs load to the same result, be it the
// same data or the same error.
func assertSameConfig(t *testing.T, want, got string) {
	t.Helper()

	wantData, wantErr := loadTestData(want)
	gotData, gotErr := loadTestData(got)

	if wantErr != nil {
		require.EqualError(t, gotErr, wantErr.Error(), "config:\n%s", got)

		return
	}

	require.NoError(t, gotErr, "config:\n%s", got)
	assert.Equal(t, wantData, gotData, "config:\n%s", got)
}

// What Omni sent for a class whose optional numbers were left blank.
func TestLoadData_BlankNumbersFromTheOmniForm(t *testing.T) {
	t.Parallel()

	data, err := loadTestData(`cpus: 2
cores: .nan
threads: .nan
memory: 4096
min_memory: .nan
disk_size: 50
storage_disk_size: .nan
pci_devices_per_machine: .nan
pool: apollo
network_interface: br0
boot_method: UEFI
architecture: amd64
`)
	require.NoError(t, err)

	assert.Equal(t, Data{
		CPUs: 2, Memory: 4096, DiskSize: 50,
		Pool: "apollo", NetworkInterface: "br0", BootMethod: "UEFI", Architecture: "amd64",
	}, data)
}

// Every field of the form, taken from the schema so that new ones are covered
// too: blank has to mean the same as left out.
func TestLoadData_AnyBlankFieldEqualsLeftOut(t *testing.T) {
	t.Parallel()

	schema := schemaProperties(t)

	for field, raw := range schema {
		for _, blank := range blankValues {
			assertSameConfig(t, "encrypted: false\n", fmt.Sprintf("encrypted: false\n%s: %s\n", field, blank)[boolOffset(field):])
		}

		property, ok := raw.(map[string]any)
		require.True(t, ok, field)

		if property["type"] != "array" {
			continue
		}

		for _, blank := range blankValues {
			assertSameConfig(t, field+": []\n", fmt.Sprintf("%s:\n  - %s\n", field, blank))
		}

		// The fields an entry needs to be valid.
		entry := map[string]string{"size": "10", "network_interface": "br1"}

		nested := nestedSchemaProperties(t, schema, field)
		for name := range nested {
			var others strings.Builder

			for required, value := range entry {
				if _, exists := nested[required]; exists && required != name {
					fmt.Fprintf(&others, ", %s: %s", required, value)
				}
			}

			for _, blank := range blankValues {
				assertSameConfig(t,
					fmt.Sprintf("%s:\n  - {%s}\n", field, strings.TrimPrefix(others.String(), ", ")),
					fmt.Sprintf("%s:\n  - {%s: %s%s}\n", field, name, blank, others.String()))
			}
		}
	}
}

// boolOffset skips the leading "encrypted: false" line when that is the field
// under test, because YAML does not allow a key twice.
func boolOffset(field string) int {
	if field == "encrypted" {
		return len("encrypted: false\n")
	}

	return 0
}

func TestLoadData_NothingSet(t *testing.T) {
	t.Parallel()

	for _, empty := range []string{"", "\n", "# nothing\n", "null", "{}", ".nan"} {
		assertSameConfig(t, "encrypted: false\n", empty)
	}
}

// Values must reach the fields as written, also those YAML could read as a
// number or a date.
func TestLoadData_KeepsValuesAsWritten(t *testing.T) {
	t.Parallel()

	data, err := loadTestData(`dataset_prefix: 2026-01-01
cpuset: 0
additional_disks:
  - {size: 10, name: 010, pool: .nan}
additional_nics:
  - {network_interface: br1, dhcp: false, mtu: .nan}
`)
	require.NoError(t, err)

	assert.Equal(t, "2026-01-01", data.DatasetPrefix)
	assert.Equal(t, "0", data.CPUSet)
	assert.Equal(t, "010", data.AdditionalDisks[0].Name)
	require.NotNil(t, data.AdditionalNICs[0].DHCP)
	assert.False(t, *data.AdditionalNICs[0].DHCP)
	assert.Zero(t, data.AdditionalNICs[0].MTU)
}

// Only blank is forgiven. A wrong value is still an error.
func TestLoadData_RejectsWrongValues(t *testing.T) {
	t.Parallel()

	for _, config := range []string{"cpus: abc", "min_memory: .inf", "memory: [1]", "additional_disks: [{size: .nan}]"} {
		_, err := loadTestData(config)
		assert.Error(t, err, config)
	}
}

// Reading the config anywhere else would bring back the failure on blank
// fields.
func TestProviderDataIsReadInOnePlace(t *testing.T) {
	t.Parallel()

	var callers []string

	for _, root := range []string{"../../internal", "../../cmd"} {
		require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}

			source, err := os.ReadFile(path)
			if strings.Contains(string(source), ".UnmarshalProviderData(") {
				callers = append(callers, filepath.Base(path))
			}

			return err
		}))
	}

	assert.Equal(t, []string{"provider_data.go"}, callers, "use decodeProviderData instead")
}

// The form has to accept a blank optional number in the first place.
func TestSchema_OptionalNumbersMayBeBlank(t *testing.T) {
	t.Parallel()

	var check func(path string, object map[string]any)

	check = func(path string, object map[string]any) {
		required, _ := object["required"].([]any)
		properties, _ := object["properties"].(map[string]any)

		for name, raw := range properties {
			property, ok := raw.(map[string]any)
			require.True(t, ok, path+name)

			for _, number := range []string{"integer", "number"} {
				if property["type"] == number {
					assert.Contains(t, required, name, `%s%s is optional: its type must be ["%s", "null"]`, path, name, number)
				}
			}

			if items, ok := property["items"].(map[string]any); ok {
				check(path+name+"[].", items)
			}
		}
	}

	check("", readSchema(t))
}
