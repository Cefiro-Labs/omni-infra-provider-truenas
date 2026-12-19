package client

import (
	"context"
	"fmt"
)

// PCIPassthroughDevice is a host PCI device as TrueNAS reports it for
// passthrough.
type PCIPassthroughDevice struct {
	Capability struct {
		Class   string `json:"class"`
		Product string `json:"product"`
		Vendor  string `json:"vendor"`
	} `json:"capability"`
	ControllerType string `json:"controller_type"`
	// Critical devices (the host's own storage, bridges, …) can never be passed
	// to a VM.
	Critical bool `json:"critical"`
	// Available is false when the device is critical, TrueNAS uses it (for
	// example an isolated GPU setting), or it has no IOMMU group.
	Available   bool   `json:"available"`
	Error       string `json:"error"`
	Description string `json:"description"`
}

// USBPassthroughDevice is a host USB device as TrueNAS reports it for
// passthrough.
type USBPassthroughDevice struct {
	Capability struct {
		Product   string `json:"product"`
		ProductID string `json:"product_id"` // "0x…"
		Vendor    string `json:"vendor"`
		VendorID  string `json:"vendor_id"` // "0x…"
	} `json:"capability"`
	Available bool   `json:"available"`
	Error     string `json:"error"`
}

// PCIPassthroughChoices returns the host PCI devices keyed by the identifier
// vm.device.create expects ("pci_0000_01_00_0").
// JSON-RPC method: vm.device.passthrough_device_choices
func (c *Client) PCIPassthroughChoices(ctx context.Context) (map[string]PCIPassthroughDevice, error) {
	var choices map[string]PCIPassthroughDevice

	if err := c.call(ctx, "vm.device.passthrough_device_choices", nil, &choices); err != nil {
		return nil, fmt.Errorf("vm.device.passthrough_device_choices failed: %w", err)
	}

	return choices, nil
}

// USBPassthroughChoices returns the host USB devices keyed by their TrueNAS
// name ("usb_1_2").
// JSON-RPC method: vm.device.usb_passthrough_choices
func (c *Client) USBPassthroughChoices(ctx context.Context) (map[string]USBPassthroughDevice, error) {
	var choices map[string]USBPassthroughDevice

	if err := c.call(ctx, "vm.device.usb_passthrough_choices", nil, &choices); err != nil {
		return nil, fmt.Errorf("vm.device.usb_passthrough_choices failed: %w", err)
	}

	return choices, nil
}

// IOMMUEnabled reports whether the host has an active IOMMU, which PCI
// passthrough needs.
// JSON-RPC method: vm.device.iommu_enabled
func (c *Client) IOMMUEnabled(ctx context.Context) (bool, error) {
	var enabled bool

	if err := c.call(ctx, "vm.device.iommu_enabled", nil, &enabled); err != nil {
		return false, fmt.Errorf("vm.device.iommu_enabled failed: %w", err)
	}

	return enabled, nil
}

// AddPCIDevice passes a host PCI device through to a VM.
func (c *Client) AddPCIDevice(ctx context.Context, vmID int, pptdev string) (*Device, error) {
	return c.AddDevice(ctx, AddDeviceRequest{
		VM: vmID,
		Attributes: map[string]any{
			"dtype":  "PCI",
			"pptdev": pptdev,
		},
	})
}

// AddUSBDevice passes the host USB device with these IDs ("0x10c4", "0xea60")
// through to a VM. IDs rather than the TrueNAS device name: the name contains
// the bus address, which changes when the device is replugged or the host
// reboots.
func (c *Client) AddUSBDevice(ctx context.Context, vmID int, vendorID, productID string) (*Device, error) {
	return c.AddDevice(ctx, AddDeviceRequest{
		VM: vmID,
		Attributes: map[string]any{
			"dtype": "USB",
			"usb": map[string]any{
				"vendor_id":  vendorID,
				"product_id": productID,
			},
		},
	})
}
