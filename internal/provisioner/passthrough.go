package provisioner

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"go.uber.org/zap"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/client"
)

// maxPassthroughDevices caps the passthrough lists of a MachineClass.
const maxPassthroughDevices = 32

var (
	pciAddressRe = regexp.MustCompile(`^(?:pci_)?(?:([0-9a-f]{4,8})[:_])?([0-9a-f]{2})[:_]([0-9a-f]{2})(?:[._]([0-7]))?$`)
	usbIDRe      = regexp.MustCompile(`^(?:0x)?([0-9a-f]{4}):(?:0x)?([0-9a-f]{4})$`)
)

// pciAddress identifies a PCI device as written in a MachineClass.
type pciAddress struct {
	// card is the TrueNAS name without the function: "pci_0000_01_00".
	card string
	// function is "0" to "7", or empty for every function of the card.
	function string
}

// parsePCIAddress accepts 0000:01:00.0, 01:00.0, the TrueNAS name
// pci_0000_01_00_0, and any of them without the function for the whole card.
func parsePCIAddress(value string) (pciAddress, error) {
	m := pciAddressRe.FindStringSubmatch(strings.ToLower(strings.TrimSpace(value)))
	if m == nil {
		return pciAddress{}, fmt.Errorf("%q is not a PCI address — use for example 0000:01:00.0, or 0000:01:00 for all functions of the card", value)
	}

	domain := m[1]
	if domain == "" {
		domain = "0000"
	}

	return pciAddress{card: "pci_" + domain + "_" + m[2] + "_" + m[3], function: m[4]}, nil
}

// usbID identifies a USB device by its vendor and product.
type usbID struct{ vendor, product string }

func (id usbID) String() string { return id.vendor + ":" + id.product }

func parseUSBID(value string) (usbID, error) {
	m := usbIDRe.FindStringSubmatch(strings.ToLower(strings.TrimSpace(value)))
	if m == nil {
		return usbID{}, fmt.Errorf("%q is not a USB device ID — use vendor:product in hexadecimal, for example 10c4:ea60 (see lsusb on TrueNAS)", value)
	}

	return usbID{vendor: m[1], product: m[2]}, nil
}

// hasPassthrough reports whether the machine needs host devices.
func (d *Data) hasPassthrough() bool {
	return len(d.PCIDevices) > 0 || len(d.USBDevices) > 0
}

func (d *Data) validatePassthrough() error {
	if len(d.PCIDevices) > maxPassthroughDevices || len(d.USBDevices) > maxPassthroughDevices {
		return fmt.Errorf("pci_devices and usb_devices can have at most %d entries each", maxPassthroughDevices)
	}

	cards := map[string]bool{}

	for i, value := range d.PCIDevices {
		address, err := parsePCIAddress(value)
		if err != nil {
			return fmt.Errorf("pci_devices[%d]: %w", i, err)
		}

		cards[address.card] = true
	}

	if d.PCIDevicesPerMachine < 0 || d.PCIDevicesPerMachine > len(cards) {
		return fmt.Errorf("pci_devices_per_machine must be between 0 and the number of cards in pci_devices (%d), got %d", len(cards), d.PCIDevicesPerMachine)
	}

	seen := map[usbID]bool{}

	for i, value := range d.USBDevices {
		id, err := parseUSBID(value)
		if err != nil {
			return fmt.Errorf("usb_devices[%d]: %w", i, err)
		}

		if seen[id] {
			return fmt.Errorf("usb_devices[%d]: %s is listed twice", i, id)
		}

		seen[id] = true
	}

	if len(d.PCIDevices) > 0 && d.MinMemory > 0 {
		return errors.New("min_memory cannot be combined with pci_devices: a VM with a PCI device locks all of its memory, so ballooning has no effect")
	}

	return nil
}

// passthroughSelection is what a machine gets from the devices its MachineClass
// lists.
type passthroughSelection struct {
	pci []string // TrueNAS device names
	usb []usbID
}

// selectPassthrough picks free host devices for a machine. The caller must hold
// p.passthroughMu until they are attached, so two machines never pick the same
// one.
func (p *Provisioner) selectPassthrough(ctx context.Context, data Data) (passthroughSelection, error) {
	var selection passthroughSelection

	if !data.hasPassthrough() {
		return selection, nil
	}

	attached, err := p.client.ListAllDevices(ctx)
	if err != nil {
		return selection, fmt.Errorf("failed to check which host devices are in use: %w", err)
	}

	if len(data.PCIDevices) > 0 {
		iommu, iommuErr := p.client.IOMMUEnabled(ctx)
		if iommuErr != nil {
			return selection, fmt.Errorf("failed to check PCI passthrough support: %w", iommuErr)
		}

		if !iommu {
			return selection, errors.New("pci_devices needs an IOMMU and TrueNAS reports none — enable VT-d or AMD-Vi in the firmware of the host")
		}

		choices, choicesErr := p.client.PCIPassthroughChoices(ctx)
		if choicesErr != nil {
			return selection, fmt.Errorf("failed to list the PCI devices of the host: %w", choicesErr)
		}

		if selection.pci, err = selectPCIDevices(data.PCIDevices, data.PCIDevicesPerMachine, choices, pciDevicesInUse(attached)); err != nil {
			return selection, err
		}
	}

	if len(data.USBDevices) > 0 {
		choices, choicesErr := p.client.USBPassthroughChoices(ctx)
		if choicesErr != nil {
			return selection, fmt.Errorf("failed to list the USB devices of the host: %w", choicesErr)
		}

		if selection.usb, err = selectUSBDevices(data.USBDevices, choices, attached); err != nil {
			return selection, err
		}
	}

	return selection, nil
}

func pciDevicesInUse(attached []client.Device) map[string]int {
	inUse := map[string]int{}

	for _, device := range attached {
		if dtype, _ := device.Attributes["dtype"].(string); dtype != "PCI" {
			continue
		}

		if name, _ := device.Attributes["pptdev"].(string); name != "" {
			inUse[strings.ToLower(name)] = device.VM
		}
	}

	return inUse
}

// selectPCIDevices picks perMachine cards (0 means all of them) whose requested
// functions are all free. The functions of a card always go to the same VM:
// they share a reset line, and usually an IOMMU group.
func selectPCIDevices(requested []string, perMachine int, choices map[string]client.PCIPassthroughDevice, inUse map[string]int) ([]string, error) {
	var order []string

	functions := map[string][]string{}

	for _, value := range requested {
		address, err := parsePCIAddress(value)
		if err != nil {
			return nil, fmt.Errorf("pci_devices: %w", err)
		}

		if _, known := functions[address.card]; !known {
			order = append(order, address.card)
			functions[address.card] = nil
		}

		if address.function != "" {
			functions[address.card] = append(functions[address.card], address.card+"_"+address.function)

			continue
		}

		for name := range choices {
			if strings.HasPrefix(name, address.card+"_") {
				functions[address.card] = append(functions[address.card], name)
			}
		}
	}

	need := perMachine
	if need == 0 {
		need = len(order)
	}

	var (
		selected []string
		problems []string
		cards    int
	)

	for _, card := range order {
		if cards == need {
			break
		}

		names := functions[card]
		sort.Strings(names)
		names = slices.Compact(names)

		if problem := pciCardProblem(card, names, choices, inUse); problem != "" {
			problems = append(problems, problem)

			continue
		}

		selected = append(selected, names...)
		cards++
	}

	if cards < need {
		return nil, fmt.Errorf("pci_devices: %d of the %d cards this machine needs are free: %s", cards, need, strings.Join(problems, "; "))
	}

	return selected, nil
}

func pciCardProblem(card string, names []string, choices map[string]client.PCIPassthroughDevice, inUse map[string]int) string {
	if len(names) == 0 {
		return card + " does not exist on the host"
	}

	for _, name := range names {
		if vm, used := inUse[name]; used {
			return fmt.Sprintf("%s is attached to VM %d", name, vm)
		}

		device, exists := choices[name]

		switch {
		case !exists:
			return name + " does not exist on the host"
		case device.Critical:
			return name + " is critical for the host and cannot be passed through"
		case !device.Available:
			reason := device.Error
			if reason == "" {
				reason = "TrueNAS uses it, or it has no IOMMU group"
			}

			return name + " is not available: " + reason
		}
	}

	return ""
}

func selectUSBDevices(requested []string, choices map[string]client.USBPassthroughDevice, attached []client.Device) ([]usbID, error) {
	onHost := map[usbID]int{}

	for _, device := range choices {
		if id, err := parseUSBID(device.Capability.VendorID + ":" + device.Capability.ProductID); err == nil {
			onHost[id]++
		}
	}

	inUse := usbDevicesInUse(choices, attached)

	selected := make([]usbID, 0, len(requested))

	for _, value := range requested {
		id, err := parseUSBID(value)
		if err != nil {
			return nil, fmt.Errorf("usb_devices: %w", err)
		}

		if onHost[id] == 0 {
			return nil, fmt.Errorf("usb_devices: %s is not plugged into the host", id)
		}

		if onHost[id] > 1 {
			return nil, fmt.Errorf("usb_devices: %d devices with ID %s are plugged into the host, which cannot be told apart", onHost[id], id)
		}

		if vm, used := inUse[id]; used {
			return nil, fmt.Errorf("usb_devices: %s is attached to VM %d", id, vm)
		}

		selected = append(selected, id)
	}

	return selected, nil
}

func usbDevicesInUse(choices map[string]client.USBPassthroughDevice, attached []client.Device) map[usbID]int {
	inUse := map[usbID]int{}

	for _, device := range attached {
		if dtype, _ := device.Attributes["dtype"].(string); dtype != "USB" {
			continue
		}

		vendor, product := "", ""

		if details, ok := device.Attributes["usb"].(map[string]any); ok {
			vendor, _ = details["vendor_id"].(string)
			product, _ = details["product_id"].(string)
		} else if name, ok := device.Attributes["device"].(string); ok {
			vendor, product = choices[name].Capability.VendorID, choices[name].Capability.ProductID
		}

		if id, err := parseUSBID(vendor + ":" + product); err == nil {
			inUse[id] = device.VM
		}
	}

	return inUse
}

// attachPassthrough attaches the selected host devices to a VM.
func (p *Provisioner) attachPassthrough(ctx context.Context, logger *zap.Logger, vmID int, selection passthroughSelection) error {
	for _, name := range selection.pci {
		if _, err := p.client.AddPCIDevice(ctx, vmID, name); err != nil {
			return fmt.Errorf("failed to attach PCI device %s: %w", name, err)
		}

		logger.Info("attached host PCI device", zap.Int("vm_id", vmID), zap.String("device", name))
	}

	for _, id := range selection.usb {
		if _, err := p.client.AddUSBDevice(ctx, vmID, "0x"+id.vendor, "0x"+id.product); err != nil {
			return fmt.Errorf("failed to attach USB device %s: %w", id, err)
		}

		logger.Info("attached host USB device", zap.Int("vm_id", vmID), zap.Stringer("device", id))
	}

	return nil
}
