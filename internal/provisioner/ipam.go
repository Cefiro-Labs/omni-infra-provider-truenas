package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/siderolabs/omni/client/pkg/infra/provision"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/bearbinary/omni-infra-provider-truenas/internal/resources"
)

// ipAllocationsAnnotation records the addresses a machine got from its IP
// pools, on the provider's own Machine resource in Omni. It is the only copy
// that survives a provider restart.
const ipAllocationsAnnotation = "truenas.omni/ip-allocations"

// minPoolPrefixBits keeps pools to at most a /16.
const minPoolPrefixBits = 16

// ipPool is a range of addresses handed out one per machine.
type ipPool struct {
	first, last netip.Addr
	subnet      netip.Prefix
}

// parseIPPool accepts a range with the subnet's prefix length
// ("192.168.1.50-192.168.1.99/24") or a whole subnet ("10.20.0.0/24").
func parseIPPool(spec string) (ipPool, error) {
	spec = strings.ReplaceAll(spec, " ", "")

	addresses, _, found := strings.Cut(spec, "/")
	if !found {
		return ipPool{}, fmt.Errorf("%q has no prefix length — use for example 192.168.1.50-192.168.1.99/24", spec)
	}

	from, to, isRange := strings.Cut(addresses, "-")

	subnet, err := netip.ParsePrefix(from + strings.TrimPrefix(spec, addresses))
	if err != nil {
		return ipPool{}, fmt.Errorf("%q is not valid — use for example 192.168.1.50-192.168.1.99/24: %w", spec, err)
	}

	if !subnet.Addr().Is4() {
		return ipPool{}, fmt.Errorf("%q: only IPv4 pools are supported", spec)
	}

	if subnet.Bits() < minPoolPrefixBits {
		return ipPool{}, fmt.Errorf("%q: the subnet must be /%d or smaller", spec, minPoolPrefixBits)
	}

	pool := ipPool{first: subnet.Addr(), subnet: subnet.Masked()}

	if !isRange {
		if subnet.Addr() != pool.subnet.Addr() {
			return ipPool{}, fmt.Errorf("%q is a single address — use a range, or the subnet %s", spec, pool.subnet)
		}

		pool.last = lastAddress(pool.subnet)

		return pool, nil
	}

	pool.last, err = netip.ParseAddr(to)
	if err != nil {
		return ipPool{}, fmt.Errorf("%q: the end of the range is not valid: %w", spec, err)
	}

	if !pool.subnet.Contains(pool.last) {
		return ipPool{}, fmt.Errorf("%q: %s is outside the subnet %s", spec, pool.last, pool.subnet)
	}

	if pool.last.Less(pool.first) {
		return ipPool{}, fmt.Errorf("%q: the range ends before it starts", spec)
	}

	return pool, nil
}

func lastAddress(subnet netip.Prefix) netip.Addr {
	b := subnet.Addr().As4()

	for bit := subnet.Bits(); bit < 32; bit++ {
		b[bit/8] |= 1 << (7 - bit%8)
	}

	return netip.AddrFrom4(b)
}

// free returns the first address of the pool that a node can use and that
// taken does not list.
func (pool ipPool) free(gateway netip.Addr, taken map[netip.Addr]string) (netip.Prefix, bool) {
	// A /31 and a /32 have no network and broadcast address.
	reserveEnds := pool.subnet.Bits() < 31
	broadcast := lastAddress(pool.subnet)

	for addr := pool.first; addr.IsValid() && !pool.last.Less(addr); addr = addr.Next() {
		if addr == gateway || (reserveEnds && (addr == pool.subnet.Addr() || addr == broadcast)) {
			continue
		}

		if _, used := taken[addr]; !used {
			return netip.PrefixFrom(addr, pool.subnet.Bits()), true
		}
	}

	return netip.Prefix{}, false
}

// ipAllocation is an address given to one NIC of a machine.
type ipAllocation struct {
	Pool    string `json:"pool"`
	Address string `json:"address"`
}

func nicKey(index int) string { return fmt.Sprintf("nic%d", index) }

// ipPools returns the pool of every NIC that has one, by NIC index (0 is the
// primary NIC).
func (d *Data) ipPools() map[int]string {
	pools := map[int]string{}

	if d.IPPool != "" {
		pools[0] = d.IPPool
	}

	for i, nic := range d.AdditionalNICs {
		if nic.IPPool != "" {
			pools[i+1] = nic.IPPool
		}
	}

	return pools
}

func readIPAllocations(machine *resources.Machine) (map[string]ipAllocation, error) {
	allocations := map[string]ipAllocation{}

	raw, ok := machine.Metadata().Annotations().Get(ipAllocationsAnnotation)
	if !ok {
		return allocations, nil
	}

	if err := json.Unmarshal([]byte(raw), &allocations); err != nil {
		return nil, fmt.Errorf("annotation %s of machine %q is not valid: %w", ipAllocationsAnnotation, machine.Metadata().ID(), err)
	}

	return allocations, nil
}

// allocatedAddress returns the address of a NIC, or an invalid prefix when the
// NIC does not use a pool.
func allocatedAddress(allocations map[string]ipAllocation, index int) (netip.Prefix, error) {
	allocation, ok := allocations[nicKey(index)]
	if !ok {
		return netip.Prefix{}, nil
	}

	prefix, err := netip.ParsePrefix(allocation.Address)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("address of %s is not valid: %w", nicKey(index), err)
	}

	return prefix, nil
}

// stepAllocateIPs gives the machine an address from each of its IP pools. It is
// a step of its own because Omni only stores the Machine resource when a step
// ends: the addresses must be recorded before a VM can use them.
func (p *Provisioner) stepAllocateIPs(ctx context.Context, logger *zap.Logger, pctx provision.Context[*resources.Machine]) (err error) {
	stepStart := time.Now()
	ctx, span := provTracer.Start(ctx, "provision.allocateIPs",
		trace.WithAttributes(attribute.String("request_id_hash", hashRequestID(pctx.GetRequestID()))),
	)
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			recordProvisionError(ctx, logger, err)
		} else {
			span.SetStatus(codes.Ok, "")
		}

		recordStepDuration(ctx, "allocateIPs", stepStart)
		span.End()
	}()

	data, err := p.loadData(pctx)
	if err != nil {
		return err
	}

	if len(data.ipPools()) == 0 {
		return nil
	}

	allocations, err := p.allocateIPs(ctx, pctx.State, data)
	if err != nil {
		return err
	}

	raw, err := json.Marshal(allocations)
	if err != nil {
		return fmt.Errorf("failed to encode the IP allocations: %w", err)
	}

	pctx.State.Metadata().Annotations().Set(ipAllocationsAnnotation, string(raw))

	for nic, allocation := range allocations {
		logger.Info("reserved a static address", zap.String("nic", nic), zap.String("address", allocation.Address))
	}

	return nil
}

func (p *Provisioner) allocateIPs(ctx context.Context, machine *resources.Machine, data Data) (map[string]ipAllocation, error) {
	if p.machineState == nil {
		return nil, errors.New("ip_pool needs access to the Omni state, where the assigned addresses are stored")
	}

	p.ipMu.Lock()
	defer p.ipMu.Unlock()

	requestID := machine.Metadata().ID()

	taken, err := p.addressesOfOtherMachines(ctx, requestID)
	if err != nil {
		return nil, err
	}

	allocations, err := readIPAllocations(machine)
	if err != nil {
		return nil, err
	}

	pools := data.ipPools()

	for index := 0; index <= len(data.AdditionalNICs); index++ {
		spec, ok := pools[index]
		if !ok {
			continue
		}

		// A retry keeps the address the machine already has.
		if current, curErr := allocatedAddress(allocations, index); curErr == nil && current.IsValid() && taken[current.Addr()] == "" {
			taken[current.Addr()] = requestID

			continue
		}

		pool, poolErr := parseIPPool(spec)
		if poolErr != nil {
			return nil, fmt.Errorf("ip_pool: %w", poolErr)
		}

		var gateway netip.Addr

		if index == 0 {
			gateway, _ = netip.ParseAddr(data.Gateway) //nolint:errcheck // validated by Data.Validate
		}

		address, found := pool.free(gateway, taken)
		if !found {
			return nil, fmt.Errorf("ip_pool %q has no free addresses left — enlarge the range or remove machines", spec)
		}

		taken[address.Addr()] = requestID
		allocations[nicKey(index)] = ipAllocation{Pool: spec, Address: address.String()}
	}

	for addr, owner := range taken {
		if owner == requestID {
			p.pendingIPs[addr] = requestID
		}
	}

	return allocations, nil
}

// addressesOfOtherMachines returns every address in use by another machine of
// this provider. An address counts once whatever pool it came from, so pools
// may overlap.
//
// Omni holds the recorded addresses. The ones handed out in this process but
// not stored yet are in p.pendingIPs. The caller must hold p.ipMu.
func (p *Provisioner) addressesOfOtherMachines(ctx context.Context, requestID string) (map[netip.Addr]string, error) {
	machines, err := safe.StateListAll[*resources.Machine](ctx, p.machineState)
	if err != nil {
		return nil, fmt.Errorf("failed to read the addresses in use from Omni: %w", err)
	}

	taken := map[netip.Addr]string{}
	known := map[string]bool{}

	for machine := range machines.All() {
		id := machine.Metadata().ID()
		known[id] = true

		if id == requestID {
			continue
		}

		allocations, readErr := readIPAllocations(machine)
		if readErr != nil {
			// Skipping it could hand out an address that is in use.
			return nil, readErr
		}

		for nic, allocation := range allocations {
			prefix, parseErr := netip.ParsePrefix(allocation.Address)
			if parseErr != nil {
				return nil, fmt.Errorf("address of %s of machine %q is not valid: %w", nic, id, parseErr)
			}

			taken[prefix.Addr()] = id
		}
	}

	for addr, owner := range p.pendingIPs {
		switch {
		case owner == requestID:
		case known[owner]:
			taken[addr] = owner
		default:
			// The machine is gone, and its addresses are free again.
			delete(p.pendingIPs, addr)
		}
	}

	return taken, nil
}
