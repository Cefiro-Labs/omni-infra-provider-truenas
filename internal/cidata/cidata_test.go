package cidata

import (
	"encoding/binary"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// readISO lists the root directory the way Linux does without Rock Ridge or
// Joliet: names in lower case, without the ".;1" suffix.
func readISO(t *testing.T, image []byte) (label string, files map[string]string) {
	t.Helper()

	require.Zero(t, len(image)%sectorSize, "the image must be a whole number of sectors")

	pvd := image[sectorPVD*sectorSize:]
	require.Equal(t, "\x01CD001\x01", string(pvd[:7]))
	require.Equal(t, uint32(len(image)/sectorSize), binary.LittleEndian.Uint32(pvd[80:]))
	require.Equal(t, uint16(sectorSize), binary.LittleEndian.Uint16(pvd[128:]))
	require.Equal(t, "\xffCD001\x01", string(image[sectorTerminator*sectorSize:][:7]))

	rootRecord := pvd[156:190]
	root := image[binary.LittleEndian.Uint32(rootRecord[2:])*sectorSize:][:binary.LittleEndian.Uint32(rootRecord[10:])]

	files = map[string]string{}

	for offset := 0; root[offset] != 0; offset += int(root[offset]) {
		record := root[offset : offset+int(root[offset])]
		require.Equal(t, binary.LittleEndian.Uint32(record[2:]), binary.BigEndian.Uint32(record[6:]))

		name := string(record[33 : 33+int(record[32])])
		if name == "\x00" || name == "\x01" {
			require.EqualValues(t, flagDirectory, record[25])

			continue
		}

		start := int(binary.LittleEndian.Uint32(record[2:])) * sectorSize
		size := int(binary.LittleEndian.Uint32(record[10:]))
		files[strings.ToLower(strings.TrimSuffix(name, ".;1"))] = string(image[start : start+size])
	}

	return strings.TrimRight(string(pvd[40:72]), " "), files
}

func TestBuild(t *testing.T) {
	t.Parallel()

	image, err := Build("request-1", []Interface{{
		MAC:         "02:aa:bb:cc:dd:ee",
		Address:     netip.MustParsePrefix("192.168.1.50/24"),
		Gateway:     netip.MustParseAddr("192.168.1.1"),
		Nameservers: []netip.Addr{netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("9.9.9.9")},
	}})
	require.NoError(t, err)

	label, files := readISO(t, image)
	assert.Equal(t, "cidata", label)
	assert.Len(t, files, 2)

	var meta map[string]string

	require.NoError(t, yaml.Unmarshal([]byte(files["meta-data"]), &meta))
	assert.Equal(t, map[string]string{"instance-id": "request-1"}, meta, "a hostname here would override the node's name")

	assert.YAMLEq(t, `
version: 2
ethernets:
  nic0:
    match:
      macaddress: "02:aa:bb:cc:dd:ee"
    addresses: [192.168.1.50/24]
    gateway4: 192.168.1.1
    nameservers:
      addresses: [192.168.1.1, 9.9.9.9]
`, files["network-config"])
}

func TestBuild_IsReproducible(t *testing.T) {
	t.Parallel()

	nic := []Interface{{MAC: "02:aa:bb:cc:dd:ee", Address: netip.MustParsePrefix("10.0.0.5/16")}}

	first, err := Build("request-1", nic)
	require.NoError(t, err)

	second, err := Build("request-1", nic)
	require.NoError(t, err)

	assert.Equal(t, first, second)
}

func TestBuild_FileLargerThanASector(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("x", sectorSize+10)

	image, err := buildISO(VolumeLabel, []isoFile{{name: "b", data: []byte("second")}, {name: "a", data: []byte(big)}})
	require.NoError(t, err)

	_, files := readISO(t, image)
	assert.Equal(t, map[string]string{"a": big, "b": "second"}, files)
}

func TestBuild_Rejects(t *testing.T) {
	t.Parallel()

	valid := Interface{MAC: "02:aa:bb:cc:dd:ee", Address: netip.MustParsePrefix("10.0.0.5/16")}

	for name, tc := range map[string]struct {
		id   string
		nics []Interface
	}{
		"no instance ID": {nics: []Interface{valid}},
		"no interfaces":  {id: "r"},
		"no MAC":         {id: "r", nics: []Interface{{Address: valid.Address}}},
		"no address":     {id: "r", nics: []Interface{{MAC: valid.MAC}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := Build(tc.id, tc.nics)
			assert.Error(t, err)
		})
	}
}
