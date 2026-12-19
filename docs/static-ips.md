# Static IP addresses

By default VMs use DHCP. Set `ip_pool` in the MachineClass to give each machine
a static IPv4 address from a range instead. The provider picks a free address
for every new machine and gives it back when the machine is deleted.

```yaml
cpus: 4
memory: 8192
disk_size: 40
pool: default
network_interface: br0
ip_pool: "192.168.1.50-192.168.1.99/24"
gateway: "192.168.1.1"
nameservers:
  - "192.168.1.1"
```

## Fields

| Field | Required | Description |
|---|---|---|
| `ip_pool` | — | A range with the prefix length of its subnet (`192.168.1.50-192.168.1.99/24`), or a whole subnet (`10.20.0.0/24`). IPv4 only, `/16` or smaller. |
| `gateway` | with `ip_pool` | Default gateway. Must be in the subnet of `ip_pool`. |
| `nameservers` | no | DNS servers. Leave it out to use the ones built into Talos (`1.1.1.1` and `8.8.8.8`). |
| `additional_nics[].ip_pool` | no | The same for an additional NIC, whether or not the primary one has a pool. The default route stays on the primary NIC. |

The gateway and the network and broadcast addresses of the subnet are never
handed out, so it is safe to use a whole subnet.

## Before you use it

- **Keep the range out of your DHCP server's scope.** The provider only knows
  the addresses it handed out itself. It does not check whether another device
  on the network uses one.
- **Give each provider its own range.** Two providers with a different
  `PROVIDER_ID` do not see each other's addresses. MachineClasses of the same
  provider can share a range, or use overlapping ones.
- **Make the range larger than the number of machines.** A rolling replacement
  adds a machine before it removes one. When no address is free, the machine
  waits with the error `ip_pool "…" has no free addresses left`.

## Changing the range

A change applies to new machines. Existing ones keep their address until they
are replaced.

## How it works

1. Before the VM exists, the provider reserves an address and stores it on the
   machine's record in Omni, in the annotation `truenas.omni/ip-allocations`. It
   survives a restart of the provider.
2. For the primary NIC it attaches a small second CD-ROM with the network
   settings, because the node has to reach Omni before Omni can send it any
   configuration. Talos reads it on every boot, so it stays attached. It is
   stored in its own dataset next to the disks of the VM and deleted with it.
3. Additional NICs get their address through a config patch in Omni.

The settings are bound to the MAC address of the NIC. Do not change it in the
TrueNAS UI.

## DHCP reservations instead

If you prefer to keep your router in charge of the addresses, use DHCP and
reserve an address per MAC. See
[DHCP reservations](networking.md#dhcp-reservations-stable-vm-ips).
