package formschema

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/client"
)

// Host is what the form needs to know from TrueNAS.
type Host interface {
	PoolNames(ctx context.Context) ([]string, error)
	NetworkInterfaceChoices(ctx context.Context) (map[string]string, error)
	PCIPassthroughChoices(ctx context.Context) (map[string]client.PCIPassthroughDevice, error)
	USBPassthroughChoices(ctx context.Context) (map[string]client.USBPassthroughDevice, error)
}

var _ Host = (*client.Client)(nil)

// FromHost adds what the host offers to the base choices. A question TrueNAS
// does not answer, for example because the API key lacks the role, leaves that
// field as free text: the result is usable even with an error.
func FromHost(ctx context.Context, host Host, base Choices) (Choices, error) {
	var errs []error

	pools, err := host.PoolNames(ctx)
	errs = append(errs, err)

	slices.Sort(pools)
	base.Pools = pools

	nics, err := host.NetworkInterfaceChoices(ctx)
	errs = append(errs, err)

	base.NetworkInterfaces = slices.Sorted(maps.Keys(nics))

	pci, err := host.PCIPassthroughChoices(ctx)
	errs = append(errs, err)

	base.PCIDevices = pciChoices(pci)

	usb, err := host.USBPassthroughChoices(ctx)
	errs = append(errs, err)

	base.USBDevices = usbChoices(usb)

	return base, errors.Join(errs...)
}

// pciChoices lists the devices that can be passed through, and cards with
// several functions also as a whole: a GPU usually needs its audio function to
// go with it.
func pciChoices(devices map[string]client.PCIPassthroughDevice) []Choice {
	var (
		choices []Choice
		cards   = map[string][]string{}
	)

	for _, name := range slices.Sorted(maps.Keys(devices)) {
		device := devices[name]

		// pci_0000_01_00_0
		parts := strings.Split(name, "_")
		if !device.Available || len(parts) != 5 || parts[0] != "pci" {
			continue
		}

		card := strings.Join(parts[1:4], ":")
		title := pciTitle(device)

		choices = append(choices, Choice{Value: card + "." + parts[4], Title: titled(card+"."+parts[4], title)})
		cards[card] = append(cards[card], title)
	}

	for card, functions := range cards {
		if len(functions) > 1 {
			choices = append(choices, Choice{
				Value: card,
				Title: titled(card, fmt.Sprintf("%s (all %d functions)", functions[0], len(functions))),
			})
		}
	}

	return sortChoices(choices)
}

func pciTitle(device client.PCIPassthroughDevice) string {
	if name := joinName(device.Capability.Vendor, device.Capability.Product); name != "" {
		return name
	}

	return device.Description
}

// usbChoices lists the devices by ID, which is how the provider attaches them.
// Two identical devices share an ID and are one entry.
func usbChoices(devices map[string]client.USBPassthroughDevice) []Choice {
	titles := map[string]string{}

	for _, device := range devices {
		vendor := strings.ToLower(strings.TrimPrefix(device.Capability.VendorID, "0x"))
		product := strings.ToLower(strings.TrimPrefix(device.Capability.ProductID, "0x"))

		if !device.Available || len(vendor) != 4 || len(product) != 4 {
			continue
		}

		titles[vendor+":"+product] = joinName(device.Capability.Vendor, device.Capability.Product)
	}

	choices := make([]Choice, 0, len(titles))
	for id, title := range titles {
		choices = append(choices, Choice{Value: id, Title: titled(id, title)})
	}

	return sortChoices(choices)
}

func joinName(vendor, product string) string {
	return strings.TrimSpace(strings.TrimSpace(vendor) + " " + strings.TrimSpace(product))
}

func titled(value, title string) string {
	if title == "" {
		return value
	}

	return value + " — " + title
}

func sortChoices(choices []Choice) []Choice {
	slices.SortFunc(choices, func(a, b Choice) int { return strings.Compare(a.Value, b.Value) })

	return choices
}
