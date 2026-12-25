package formschema

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/client"
)

func staticSchema(t *testing.T) string {
	t.Helper()

	raw, err := os.ReadFile("../../cmd/omni-infra-provider-truenas/data/schema.json")
	require.NoError(t, err)

	return string(raw)
}

// at returns the object at a path of a schema.
func at(t *testing.T, schema string, path ...string) map[string]any {
	t.Helper()

	var node map[string]any
	require.NoError(t, json.Unmarshal([]byte(schema), &node))

	for _, key := range path {
		next, ok := node[key].(map[string]any)
		require.True(t, ok, "no object at %v", path)

		node = next
	}

	return node
}

func property(t *testing.T, schema string, path ...string) map[string]any {
	t.Helper()

	return at(t, schema, append([]string{"properties"}, path...)...)
}

var hostChoices = Choices{
	Pools:                   []string{"fast", "tank"},
	NetworkInterfaces:       []string{"br0", "vlan100"},
	PCIDevices:              []Choice{{Value: "0000:01:00.0", Title: "0000:01:00.0 — NVIDIA GA104"}},
	USBDevices:              []Choice{{Value: "1a6e:089a", Title: "1a6e:089a — Global Unichip Corp."}},
	Extensions:              []string{"siderolabs/tailscale"},
	DefaultPool:             "tank",
	DefaultVMDataset:        "vms/omni-vms",
	DefaultISOPool:          "fast",
	DefaultISODataset:       "isos/talos",
	DefaultNetworkInterface: "br0",
	DefaultBootMethod:       "BIOS",
}

func TestRender_FillsTheRealSchema(t *testing.T) {
	t.Parallel()

	out, err := Render(staticSchema(t), hostChoices)
	require.NoError(t, err)

	pool := property(t, out, "pool")
	assert.Equal(t, []any{"fast", "tank"}, pool["enum"])
	assert.Equal(t, "tank", pool["default"])
	assert.NotContains(t, pool, "pattern")
	assert.NotEmpty(t, pool["description"])

	assert.Equal(t, "vms/omni-vms", property(t, out, "vm_dataset")["default"])

	isoPool := property(t, out, "iso_pool")
	assert.Equal(t, []any{"fast", "tank"}, isoPool["enum"])
	assert.Equal(t, "fast", isoPool["default"])
	assert.NotContains(t, isoPool, "pattern")

	assert.Equal(t, "isos/talos", property(t, out, "iso_dataset")["default"])

	assert.Equal(t, []any{"br0", "vlan100"}, property(t, out, "network_interface")["enum"])
	assert.Equal(t, "br0", property(t, out, "network_interface")["default"])
	assert.Equal(t, "BIOS", property(t, out, "boot_method")["default"])
	assert.Equal(t, []any{"UEFI", "BIOS"}, property(t, out, "boot_method")["enum"])

	diskPool := property(t, out, "additional_disks", "items", "properties", "pool")
	assert.Equal(t, []any{"fast", "tank"}, diskPool["enum"])
	assert.NotContains(t, diskPool, "default", "an unset pool means the pool of the machine")

	assert.Equal(t, []any{"br0", "vlan100"}, property(t, out, "additional_nics", "items", "properties", "network_interface")["enum"])
	assert.Equal(t, []any{"siderolabs/tailscale"}, property(t, out, "extensions", "items")["enum"])

	assert.Equal(t,
		[]any{map[string]any{"const": "0000:01:00.0", "title": "0000:01:00.0 — NVIDIA GA104"}},
		property(t, out, "pci_devices", "items")["oneOf"])
	assert.Equal(t,
		[]any{map[string]any{"const": "1a6e:089a", "title": "1a6e:089a — Global Unichip Corp."}},
		property(t, out, "usb_devices", "items")["oneOf"])
}

// Omni shows the fields in the order of the document.
func TestRender_KeepsTheFieldOrder(t *testing.T) {
	t.Parallel()

	order := func(schema string) []string {
		root, err := parseObject([]byte(schema))
		require.NoError(t, err)

		properties, err := parseObject(root.values["properties"])
		require.NoError(t, err)

		return properties.keys
	}

	static := staticSchema(t)

	out, err := Render(static, hostChoices)
	require.NoError(t, err)
	assert.Equal(t, order(static), order(out))
	assert.Equal(t, "cpus", order(out)[0])
}

// A host that answers nothing leaves the form as it was.
func TestRender_WithoutChoicesChangesNothing(t *testing.T) {
	t.Parallel()

	static := staticSchema(t)

	out, err := Render(static, Choices{})
	require.NoError(t, err)
	assert.JSONEq(t, static, out)
}

// A default that is not in the list would make every new class invalid.
func TestRender_DropsADefaultTheHostDoesNotHave(t *testing.T) {
	t.Parallel()

	out, err := Render(staticSchema(t), Choices{Pools: []string{"tank"}, DefaultPool: "gone"})
	require.NoError(t, err)
	assert.NotContains(t, property(t, out, "pool"), "default")
}

func TestRender_RejectsABrokenSchema(t *testing.T) {
	t.Parallel()

	for _, schema := range []string{"", "[]", `{"properties":`, `{"type":"object"}`, `{"properties":{"pool":"x"}}`} {
		_, err := Render(schema, hostChoices)
		assert.Error(t, err, "schema %q", schema)
	}
}

type fakeHost struct {
	pools []string
	nics  map[string]string
	pci   map[string]client.PCIPassthroughDevice
	usb   map[string]client.USBPassthroughDevice
	err   error
}

func (h fakeHost) PoolNames(context.Context) ([]string, error) { return h.pools, nil }

func (h fakeHost) NetworkInterfaceChoices(context.Context) (map[string]string, error) {
	return h.nics, nil
}

func (h fakeHost) PCIPassthroughChoices(context.Context) (map[string]client.PCIPassthroughDevice, error) {
	return h.pci, h.err
}

func (h fakeHost) USBPassthroughChoices(context.Context) (map[string]client.USBPassthroughDevice, error) {
	return h.usb, nil
}

func pciDevice(vendor, product string, available bool) client.PCIPassthroughDevice {
	var d client.PCIPassthroughDevice

	d.Capability.Vendor = vendor
	d.Capability.Product = product
	d.Available = available

	return d
}

func usbDevice(vendorID, productID, product string) client.USBPassthroughDevice {
	var d client.USBPassthroughDevice

	d.Capability.VendorID = vendorID
	d.Capability.ProductID = productID
	d.Capability.Product = product
	d.Available = true

	return d
}

func TestFromHost(t *testing.T) {
	t.Parallel()

	got, err := FromHost(context.Background(), fakeHost{
		pools: []string{"tank", "fast"},
		nics:  map[string]string{"vlan100": "vlan100", "br0": "br0"},
		pci: map[string]client.PCIPassthroughDevice{
			"pci_0000_01_00_1": pciDevice("NVIDIA", "GA104 Audio", true),
			"pci_0000_01_00_0": pciDevice("NVIDIA", "GA104", true),
			"pci_0000_02_00_0": pciDevice("", "", true),
			"pci_0000_00_17_0": pciDevice("Intel", "SATA", false),
		},
		usb: map[string]client.USBPassthroughDevice{
			"usb_1_2": usbDevice("0x1A6E", "0x089a", "Coral"),
			"usb_1_3": usbDevice("0x1A6E", "0x089a", "Coral"),
			"usb_1_4": usbDevice("", "", "Unknown"),
		},
	}, Choices{DefaultPool: "tank"})
	require.NoError(t, err)

	assert.Equal(t, "tank", got.DefaultPool)
	assert.Equal(t, []string{"fast", "tank"}, got.Pools)
	assert.Equal(t, []string{"br0", "vlan100"}, got.NetworkInterfaces)
	assert.Equal(t, []Choice{
		{Value: "0000:01:00", Title: "0000:01:00 — NVIDIA GA104 (all 2 functions)"},
		{Value: "0000:01:00.0", Title: "0000:01:00.0 — NVIDIA GA104"},
		{Value: "0000:01:00.1", Title: "0000:01:00.1 — NVIDIA GA104 Audio"},
		{Value: "0000:02:00.0", Title: "0000:02:00.0"},
	}, got.PCIDevices)
	assert.Equal(t, []Choice{{Value: "1a6e:089a", Title: "1a6e:089a — Coral"}}, got.USBDevices)
}

// What the form offers has to be what the static schema, and so the provider,
// accepts.
func TestFromHost_ValuesMatchTheSchemaPatterns(t *testing.T) {
	t.Parallel()

	static := staticSchema(t)

	got, err := FromHost(context.Background(), fakeHost{
		pci: map[string]client.PCIPassthroughDevice{
			"pci_0000_01_00_0": pciDevice("a", "b", true),
			"pci_0000_01_00_1": pciDevice("a", "b", true),
		},
		usb: map[string]client.USBPassthroughDevice{"usb_1_2": usbDevice("0x1a6e", "0x089a", "Coral")},
	}, Choices{})
	require.NoError(t, err)

	for field, choices := range map[string][]Choice{"pci_devices": got.PCIDevices, "usb_devices": got.USBDevices} {
		require.NotEmpty(t, choices)

		pattern, _ := property(t, static, field, "items")["pattern"].(string)
		for _, choice := range choices {
			assert.Regexp(t, regexp.MustCompile(pattern), choice.Value)
		}
	}
}

func TestFromHost_KeepsWhatItCouldRead(t *testing.T) {
	t.Parallel()

	got, err := FromHost(context.Background(), fakeHost{pools: []string{"tank"}, err: errors.New("not authorized")}, Choices{})
	require.ErrorContains(t, err, "not authorized")
	assert.Equal(t, []string{"tank"}, got.Pools)
	assert.Empty(t, got.PCIDevices)
}

func TestRefresher(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	published := "old"
	renderErr := error(nil)

	r := &Refresher{
		ProviderID: "truenas",
		State:      st,
		Logger:     zaptest.NewLogger(t),
		Render:     func(context.Context) (string, error) { return published, renderErr },
	}

	require.Error(t, r.refresh(ctx), "the SDK has not published the status yet")

	status := infra.NewProviderStatus("truenas")
	status.TypedSpec().Value.Schema = "old"
	status.TypedSpec().Value.Name = "TrueNAS"
	status.Metadata().Annotations().Set("lease", "mine")
	require.NoError(t, st.Create(ctx, status))

	current := func() *infra.ProviderStatus {
		res, err := safe.StateGet[*infra.ProviderStatus](ctx, st, status.Metadata())
		require.NoError(t, err)

		return res
	}

	version := current().Metadata().Version()

	require.NoError(t, r.refresh(ctx))
	assert.Equal(t, version, current().Metadata().Version(), "nothing changed, nothing to write")

	published, renderErr = "broken", errors.New("host is away")
	require.Error(t, r.refresh(ctx))
	assert.Equal(t, "old", current().TypedSpec().Value.Schema)

	published, renderErr = "new", nil

	require.NoError(t, r.refresh(ctx))
	assert.Equal(t, "new", current().TypedSpec().Value.Schema)
	assert.Equal(t, "TrueNAS", current().TypedSpec().Value.Name)

	lease, _ := current().Metadata().Annotations().Get("lease")
	assert.Equal(t, "mine", lease, "the singleton lease is on the same resource")
}

func TestRefresher_RunStopsWithTheContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	called := make(chan struct{}, 1)

	r := &Refresher{
		ProviderID: "truenas",
		State:      state.WrapCore(inmem.NewState()),
		Interval:   time.Millisecond,
		Logger:     zaptest.NewLogger(t),
		Render: func(context.Context) (string, error) {
			select {
			case called <- struct{}{}:
			default:
			}

			return "", errors.New("host is away")
		},
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		r.Run(ctx)
	}()

	<-called
	cancel()
	<-done
}
