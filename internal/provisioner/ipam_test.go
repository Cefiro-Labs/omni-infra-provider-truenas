package provisioner

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseIPPool(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		spec, first, last, subnet, err string
	}{
		{spec: "192.168.1.50-192.168.1.99/24", first: "192.168.1.50", last: "192.168.1.99", subnet: "192.168.1.0/24"},
		{spec: " 192.168.1.50 - 192.168.1.99 / 24 ", first: "192.168.1.50", last: "192.168.1.99", subnet: "192.168.1.0/24"},
		{spec: "10.20.0.0/24", first: "10.20.0.0", last: "10.20.0.255", subnet: "10.20.0.0/24"},
		{spec: "10.0.0.7-10.0.0.7/29", first: "10.0.0.7", last: "10.0.0.7", subnet: "10.0.0.0/29"},
		{spec: "192.168.1.50-192.168.1.99", err: "prefix length"},
		{spec: "192.168.1.50/24", err: "single address"},
		{spec: "192.168.1.99-192.168.1.50/24", err: "ends before it starts"},
		{spec: "192.168.1.50-192.168.2.99/24", err: "outside the subnet"},
		{spec: "10.0.0.0/8", err: "/16 or smaller"},
		{spec: "fd00::1-fd00::9/64", err: "only IPv4"},
		{spec: "192.168.1.50-nope/24", err: "not valid"},
		{spec: "nope/24", err: "not valid"},
		{spec: "", err: "prefix length"},
	} {
		t.Run(tt.spec, func(t *testing.T) {
			t.Parallel()

			pool, err := parseIPPool(tt.spec)
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.first, pool.first.String())
			assert.Equal(t, tt.last, pool.last.String())
			assert.Equal(t, tt.subnet, pool.subnet.String())
		})
	}
}

func TestIPPoolFree(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name, spec, gateway, want string
		taken                     []string
	}{
		{name: "skips network address and gateway", spec: "10.0.0.0/29", gateway: "10.0.0.1", want: "10.0.0.2/29"},
		{name: "skips used addresses", spec: "10.0.0.2-10.0.0.5/29", taken: []string{"10.0.0.2", "10.0.0.3"}, want: "10.0.0.4/29"},
		{name: "never the broadcast address", spec: "10.0.0.6-10.0.0.7/29", taken: []string{"10.0.0.6"}},
		{name: "full", spec: "10.0.0.2-10.0.0.3/29", taken: []string{"10.0.0.2", "10.0.0.3"}},
		{name: "both addresses of a /31", spec: "10.0.0.0/31", taken: []string{"10.0.0.0"}, want: "10.0.0.1/31"},
		{name: "end of the address space", spec: "255.255.255.255-255.255.255.255/32", taken: []string{"255.255.255.255"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			pool, err := parseIPPool(tt.spec)
			require.NoError(t, err)

			taken := map[netip.Addr]string{}
			for _, addr := range tt.taken {
				taken[netip.MustParseAddr(addr)] = "other"
			}

			gateway, _ := netip.ParseAddr(tt.gateway)

			got, ok := pool.free(gateway, taken)
			require.Equal(t, tt.want != "", ok)

			if ok {
				assert.Equal(t, tt.want, got.String())
			}
		})
	}
}

const ipPoolData = `
cpus: 2
memory: 2048
ip_pool: 192.168.1.50-192.168.1.52/24
gateway: 192.168.1.1
`

// allocate runs the allocation step and stores the machine the way Omni does
// after a successful step.
func allocate(t *testing.T, p *Provisioner, st state.State, r *testRequest) (map[string]ipAllocation, error) {
	t.Helper()

	if err := p.stepAllocateIPs(t.Context(), testLogger(), r.Context); err != nil {
		return nil, err
	}

	if st != nil {
		storeMachine(t, st, r)
	}

	allocations, err := readIPAllocations(r.State)
	require.NoError(t, err)

	return allocations, nil
}

func storeMachine(t *testing.T, st state.State, r *testRequest) {
	t.Helper()

	machine := r.State.DeepCopy()

	existing, err := st.Get(t.Context(), machine.Metadata())
	if state.IsNotFoundError(err) {
		require.NoError(t, st.Create(t.Context(), machine))

		return
	}

	require.NoError(t, err)
	machine.Metadata().SetVersion(existing.Metadata().Version())
	require.NoError(t, st.Update(t.Context(), machine))
}

func TestAllocateIPs_GivesEveryMachineItsOwnAddress(t *testing.T) {
	t.Parallel()

	st := newTestState()
	p := newFakeTrueNAS(t).provisioner(WithMachineState(st))

	for i, want := range []string{"192.168.1.50/24", "192.168.1.51/24", "192.168.1.52/24"} {
		allocations, err := allocate(t, p, st, newTestRequest(fmt.Sprintf("m%d", i), "v1.13.0", "", ipPoolData))
		require.NoError(t, err)
		assert.Equal(t, want, allocations["nic0"].Address)
	}

	_, err := allocate(t, p, st, newTestRequest("m3", "v1.13.0", "", ipPoolData))
	require.ErrorContains(t, err, "no free addresses left")

	// A deleted machine frees its address, also for a provider that just
	// handed it out.
	require.NoError(t, st.Destroy(t.Context(), newTestMachine("m1").Metadata()))

	allocations, err := allocate(t, p, st, newTestRequest("m3", "v1.13.0", "", ipPoolData))
	require.NoError(t, err)
	assert.Equal(t, "192.168.1.51/24", allocations["nic0"].Address)
}

func TestAllocateIPs_RetryKeepsTheAddress(t *testing.T) {
	t.Parallel()

	st := newTestState()
	p := newFakeTrueNAS(t).provisioner(WithMachineState(st))

	_, err := allocate(t, p, st, newTestRequest("first", "v1.13.0", "", ipPoolData))
	require.NoError(t, err)

	r := newTestRequest("second", "v1.13.0", "", ipPoolData)
	before, err := allocate(t, p, st, r)
	require.NoError(t, err)

	require.NoError(t, st.Destroy(t.Context(), newTestMachine("first").Metadata()))

	// Also after a restart of the provider, which only has Omni to go by.
	for _, again := range []*Provisioner{p, newFakeTrueNAS(t).provisioner(WithMachineState(st))} {
		after, err := allocate(t, again, st, r)
		require.NoError(t, err)
		assert.Equal(t, before, after)
	}
}

func TestAllocateIPs_ConcurrentMachinesNotStoredYet(t *testing.T) {
	t.Parallel()

	st := newTestState()
	p := newFakeTrueNAS(t).provisioner(WithMachineState(st))

	const machines = 20

	data := `{cpus: 2, memory: 2048, ip_pool: 10.0.0.0/24, gateway: 10.0.0.1}`

	var (
		wg        sync.WaitGroup
		addresses = make([]string, machines)
		errs      = make([]error, machines)
	)

	for i := range machines {
		r := newTestRequest(fmt.Sprintf("m%d", i), "v1.13.0", "", data)

		// Omni has the machine, but not its address: that is stored when the
		// step is over.
		require.NoError(t, st.Create(t.Context(), r.State.DeepCopy()))

		wg.Go(func() {
			if errs[i] = p.stepAllocateIPs(context.Background(), testLogger(), r.Context); errs[i] == nil {
				var allocations map[string]ipAllocation

				allocations, errs[i] = readIPAllocations(r.State)
				addresses[i] = allocations["nic0"].Address
			}
		})
	}

	wg.Wait()

	seen := map[string]bool{}

	for i, address := range addresses {
		require.NoError(t, errs[i])
		assert.NotEmpty(t, address)
		assert.False(t, seen[address], "%s was handed out twice", address)
		seen[address] = true
	}
}

func TestAllocateIPs_OverlappingPoolsAndSeveralNICs(t *testing.T) {
	t.Parallel()

	st := newTestState()
	p := newFakeTrueNAS(t).provisioner(WithMachineState(st))

	first, err := allocate(t, p, st, newTestRequest("a", "v1.13.0", "", `
cpus: 2
memory: 2048
ip_pool: 10.0.0.10-10.0.0.20/24
gateway: 10.0.0.1
additional_nics:
  - network_interface: br1
  - network_interface: br2
    ip_pool: 10.0.0.10-10.0.0.11/24
`))
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.10/24", first["nic0"].Address)
	assert.NotContains(t, first, "nic1", "a NIC without a pool uses DHCP")
	assert.Equal(t, "10.0.0.11/24", first["nic2"].Address)

	second, err := allocate(t, p, st, newTestRequest("b", "v1.13.0", "", `{cpus: 2, memory: 2048, ip_pool: 10.0.0.0/24, gateway: 10.0.0.1}`))
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.2/24", second["nic0"].Address)

	third, err := allocate(t, p, st, newTestRequest("c", "v1.13.0", "", `{cpus: 2, memory: 2048, ip_pool: 10.0.0.10-10.0.0.15/24, gateway: 10.0.0.1}`))
	require.NoError(t, err)
	assert.Equal(t, "10.0.0.12/24", third["nic0"].Address)
}

func TestAllocateIPs_FailsRatherThanGuess(t *testing.T) {
	t.Parallel()

	t.Run("no access to Omni", func(t *testing.T) {
		t.Parallel()

		_, err := allocate(t, newFakeTrueNAS(t).provisioner(), nil, newTestRequest("m", "v1.13.0", "", ipPoolData))
		require.ErrorContains(t, err, "needs access to the Omni state")
	})

	t.Run("Omni cannot be read", func(t *testing.T) {
		t.Parallel()

		st := brokenListState{State: newTestState()}
		_, err := allocate(t, newFakeTrueNAS(t).provisioner(WithMachineState(st)), nil, newTestRequest("m", "v1.13.0", "", ipPoolData))
		require.ErrorContains(t, err, "connection lost")
	})

	for name, annotation := range map[string]string{
		"corrupt annotation": `{"nic0":`,
		"corrupt address":    `{"nic0":{"address":"nope"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			st := newTestState()
			other := newTestMachine("other")
			other.Metadata().Annotations().Set(ipAllocationsAnnotation, annotation)
			require.NoError(t, st.Create(t.Context(), other))

			_, err := allocate(t, newFakeTrueNAS(t).provisioner(WithMachineState(st)), nil, newTestRequest("m", "v1.13.0", "", ipPoolData))
			require.ErrorContains(t, err, `"other"`)
		})
	}
}

func TestAllocateIPs_DHCPMachinesNeedNothing(t *testing.T) {
	t.Parallel()

	r := newTestRequest("m", "v1.13.0", "", `{cpus: 2, memory: 2048}`)

	allocations, err := allocate(t, newFakeTrueNAS(t).provisioner(), nil, r)
	require.NoError(t, err)
	assert.Empty(t, allocations)
	assert.Empty(t, r.State.Metadata().Annotations().Raw())
}

type brokenListState struct{ state.State }

func (brokenListState) List(context.Context, resource.Kind, ...state.ListOption) (resource.List, error) {
	return resource.List{}, errors.New("connection lost")
}
