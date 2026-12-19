# PCI and USB passthrough

A MachineClass can give its machines devices of the TrueNAS host: a GPU, an HBA,
a Coral TPU, a Zigbee stick.

## GPU example

```yaml
cpus: 8
memory: 16384
disk_size: 100
pool: default
network_interface: br0
pci_devices:
  - "0000:01:00"
extensions:
  - siderolabs/nvidia-open-gpu-kernel-modules-lts
  - siderolabs/nvidia-container-toolkit-lts
```

The driver comes from the Talos extensions. What the cluster needs on top of
them is in the Talos documentation for your GPU.

## Fields

| Field | Description |
|---|---|
| `pci_devices` | PCI addresses on the host. `0000:01:00.0` is one function, `0000:01:00` the whole card, which is what you want for a GPU with its audio function. |
| `pci_devices_per_machine` | How many of the listed cards each machine gets. `0`, the default, gives every machine all of them. |
| `usb_devices` | USB devices as `vendor:product`, for example `1a6e:089a`. Every machine gets all of them. |

The form in Omni lists the devices of the host with their names, so you normally
do not have to look up any address.

## Several GPUs

A device belongs to one VM at a time. To run three workers with a GPU each, list
all the cards and set how many a machine gets:

```yaml
pci_devices:
  - "0000:01:00"
  - "0000:41:00"
  - "0000:81:00"
pci_devices_per_machine: 1
```

Each new machine takes the first card that is free. When none is, the machine
waits with an error that says which VM holds each card. Rolling replacements that
add a machine first therefore need one spare card; without one, replace the
machines by scaling down and up.

## Requirements

- **PCI:** an IOMMU, enabled in the firmware of the host (VT-d on Intel, AMD-Vi
  on AMD). `midclt call vm.device.iommu_enabled` on TrueNAS must say `True`.
- TrueNAS must consider the device available. It refuses devices the host itself
  depends on. A GPU that TrueNAS uses for its console or its apps has to be
  isolated first, under **System > Advanced Settings > Isolated GPU Device(s)**.
- The other devices in the same IOMMU group have to go to the same VM.

## Limits

- `min_memory` cannot be combined with `pci_devices`: a VM with a PCI device
  locks all of its memory, so it cannot give any back.
- Two USB devices with the same `vendor:product` are refused, because the
  provider cannot tell them apart.
- A machine with devices stays on this host, like every VM of this provider.
  There is no scheduling across hosts.
- A MachineClass change applies to new machines. Existing VMs keep their devices.
