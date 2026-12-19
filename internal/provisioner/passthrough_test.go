package provisioner

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/client"
)

func TestParsePCIAddress(t *testing.T) {
	t.Parallel()

	for value, want := range map[string]pciAddress{
		"0000:01:00.0":       {card: "pci_0000_01_00", function: "0"},
		"01:00.1":            {card: "pci_0000_01_00", function: "1"},
		"0000:01:00":         {card: "pci_0000_01_00"},
		" 0000:C1:0A.7 ":     {card: "pci_0000_c1_0a", function: "7"},
		"pci_0000_01_00_0":   {card: "pci_0000_01_00", function: "0"},
		"pci_0000_01_00":     {card: "pci_0000_01_00"},
		"10000:e1:00.0":      {card: "pci_10000_e1_00", function: "0"},
		"pci_0000_c1_0a_7\n": {card: "pci_0000_c1_0a", function: "7"},
	} {
		got, err := parsePCIAddress(value)
		require.NoError(t, err, value)
		assert.Equal(t, want, got, value)
	}

	for _, value := range []string{"", "nvidia", "0000:01:00.8", "0000:01", "0000:01:00.0.0", "0000:01:00.0; rm"} {
		_, err := parsePCIAddress(value)
		assert.Error(t, err, value)
	}
}

func TestParseUSBID(t *testing.T) {
	t.Parallel()

	for _, value := range []string{"10c4:ea60", "0x10C4:0xEA60", " 10c4:ea60 "} {
		id, err := parseUSBID(value)
		require.NoError(t, err, value)
		assert.Equal(t, "10c4:ea60", id.String())
	}

	for _, value := range []string{"", "10c4", "10c4:ea6", "usb_1_2"} {
		_, err := parseUSBID(value)
		assert.Error(t, err, value)
	}
}

func TestSelectPCIDevices(t *testing.T) {
	t.Parallel()

	free := client.PCIPassthroughDevice{Available: true}

	choices := map[string]client.PCIPassthroughDevice{
		"pci_0000_01_00_0": free,
		"pci_0000_01_00_1": free,
		"pci_0000_02_00_0": free,
		"pci_0000_02_00_1": free,
		"pci_0000_03_00_0": {Critical: true},
		"pci_0000_04_00_0": {Error: "in use by the nvidia driver"},
		"pci_0000_05_00_0": {},
	}

	for _, tt := range []struct {
		name       string
		requested  []string
		perMachine int
		inUse      map[string]int
		want       []string
		err        string
	}{
		{name: "one function", requested: []string{"0000:01:00.0"}, want: []string{"pci_0000_01_00_0"}},
		{name: "the whole card", requested: []string{"0000:01:00"}, want: []string{"pci_0000_01_00_0", "pci_0000_01_00_1"}},
		{
			name: "a card and one of its functions", requested: []string{"0000:01:00", "0000:01:00.1"},
			want: []string{"pci_0000_01_00_0", "pci_0000_01_00_1"},
		},
		{
			name: "all cards", requested: []string{"0000:02:00", "0000:01:00.0"},
			want: []string{"pci_0000_02_00_0", "pci_0000_02_00_1", "pci_0000_01_00_0"},
		},
		{name: "the first free card", requested: []string{"0000:01:00", "0000:02:00"}, perMachine: 1, want: []string{"pci_0000_01_00_0", "pci_0000_01_00_1"}},
		{
			name: "the next card when the first is in use", requested: []string{"0000:01:00", "0000:02:00"}, perMachine: 1,
			inUse: map[string]int{"pci_0000_01_00_1": 7}, want: []string{"pci_0000_02_00_0", "pci_0000_02_00_1"},
		},
		{
			name: "no card left", requested: []string{"0000:01:00", "0000:02:00"}, perMachine: 1,
			inUse: map[string]int{"pci_0000_01_00_0": 7, "pci_0000_02_00_0": 8}, err: "0 of the 1 cards this machine needs are free: pci_0000_01_00_0 is attached to VM 7; pci_0000_02_00_0 is attached to VM 8",
		},
		{name: "one of all is in use", requested: []string{"0000:01:00", "0000:02:00"}, inUse: map[string]int{"pci_0000_01_00_0": 7}, err: "1 of the 2 cards"},
		{name: "unknown card", requested: []string{"0000:09:00"}, err: "pci_0000_09_00 does not exist"},
		{name: "unknown function", requested: []string{"0000:02:00.5"}, err: "pci_0000_02_00_5 does not exist"},
		{name: "critical", requested: []string{"0000:03:00.0"}, err: "critical for the host"},
		{name: "unavailable", requested: []string{"0000:04:00.0"}, err: "in use by the nvidia driver"},
		{name: "unavailable without a reason", requested: []string{"0000:05:00.0"}, err: "no IOMMU group"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := selectPCIDevices(tt.requested, tt.perMachine, choices, tt.inUse)
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func usbChoice(vendor, product string) client.USBPassthroughDevice {
	var device client.USBPassthroughDevice

	device.Capability.VendorID = vendor
	device.Capability.ProductID = product
	device.Available = true

	return device
}

func TestSelectUSBDevices(t *testing.T) {
	t.Parallel()

	choices := map[string]client.USBPassthroughDevice{
		"usb_1_2": usbChoice("0x10c4", "0xea60"),
		"usb_1_3": usbChoice("0x046d", "0xc52b"),
		"usb_1_4": usbChoice("0x046d", "0xc52b"),
		"usb_1_5": {Error: "unreadable"},
	}

	byIDs := client.Device{VM: 7, Attributes: map[string]any{"dtype": "USB", "usb": map[string]any{"vendor_id": "0x10c4", "product_id": "0xea60"}}}
	byName := client.Device{VM: 8, Attributes: map[string]any{"dtype": "USB", "device": "usb_1_2"}}

	for _, tt := range []struct {
		name, device, err string
		attached          []client.Device
	}{
		{name: "free", device: "10c4:ea60"},
		{name: "attached by IDs", device: "10c4:ea60", attached: []client.Device{byIDs}, err: "attached to VM 7"},
		{name: "attached by name", device: "10c4:ea60", attached: []client.Device{byName}, err: "attached to VM 8"},
		{name: "not plugged in", device: "1234:5678", err: "not plugged into the host"},
		{name: "ambiguous", device: "046d:c52b", err: "2 devices"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := selectUSBDevices([]string{tt.device}, choices, tt.attached)
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)

				return
			}

			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.Equal(t, tt.device, got[0].String())
		})
	}
}

func TestValidatePassthrough(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, err string
		data      Data
	}{
		{name: "none"},
		{name: "valid", data: Data{PCIDevices: []string{"0000:01:00"}, USBDevices: []string{"10c4:ea60"}}},
		{name: "one card each", data: Data{PCIDevices: []string{"0000:01:00", "0000:02:00"}, PCIDevicesPerMachine: 1}},
		{name: "bad PCI address", data: Data{PCIDevices: []string{"gpu"}}, err: "pci_devices[0]"},
		{name: "bad USB ID", data: Data{USBDevices: []string{"stick"}}, err: "usb_devices[0]"},
		{name: "USB device twice", data: Data{USBDevices: []string{"10c4:ea60", "0x10c4:0xea60"}}, err: "listed twice"},
		{
			name: "more per machine than cards", err: "number of cards in pci_devices (1)",
			data: Data{PCIDevices: []string{"0000:01:00.0", "0000:01:00.1"}, PCIDevicesPerMachine: 2},
		},
		{name: "per machine without cards", data: Data{PCIDevicesPerMachine: 1}, err: "pci_devices_per_machine"},
		{name: "negative per machine", data: Data{PCIDevices: []string{"0000:01:00"}, PCIDevicesPerMachine: -1}, err: "pci_devices_per_machine"},
		{name: "ballooning", data: Data{PCIDevices: []string{"0000:01:00"}, MinMemory: 1024}, err: "min_memory"},
		{name: "too many", data: Data{USBDevices: make([]string, maxPassthroughDevices+1)}, err: "at most"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := tt.data.validatePassthrough()
			if tt.err == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.err)
			}
		})
	}
}
