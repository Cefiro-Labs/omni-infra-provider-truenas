package main

import (
	"context"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	truenasclient "github.com/bearbinary/omni-infra-provider-truenas/internal/client"
	"github.com/bearbinary/omni-infra-provider-truenas/internal/singleton"
)

func testLease(t *testing.T, st state.State) *singleton.Lease {
	t.Helper()

	lease, err := singleton.New(st, singleton.Config{
		ProviderID:      "truenas",
		RefreshInterval: 5 * time.Millisecond,
		StaleAfter:      time.Minute,
	}, zap.NewNop())
	require.NoError(t, err)

	return lease
}

// Two active providers would race on the same VMs, so without standby the
// second one has to stop.
func TestAcquireLease_FailsWhenHeld(t *testing.T) {
	t.Setenv("PROVIDER_SINGLETON_STANDBY", "")

	st := state.WrapCore(inmem.NewState())
	require.NoError(t, testLease(t, st).Acquire(context.Background()))

	err := acquireLease(context.Background(), testLease(t, st), 5*time.Millisecond, zap.NewNop())
	require.ErrorIs(t, err, singleton.ErrLeaseHeld)
}

func TestAcquireLease_StandbyTakesOver(t *testing.T) {
	t.Setenv("PROVIDER_SINGLETON_STANDBY", "true")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st := state.WrapCore(inmem.NewState())

	active := testLease(t, st)
	require.NoError(t, active.Acquire(ctx))

	acquired := make(chan error, 1)
	go func() { acquired <- acquireLease(ctx, testLease(t, st), 5*time.Millisecond, zap.NewNop()) }()

	select {
	case err := <-acquired:
		t.Fatalf("took the lease while the other instance is active: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	active.Release(ctx)
	require.NoError(t, <-acquired)
}

func TestAcquireLease_StandbyStopsWithTheProcess(t *testing.T) {
	t.Setenv("PROVIDER_SINGLETON_STANDBY", "true")

	st := state.WrapCore(inmem.NewState())
	require.NoError(t, testLease(t, st).Acquire(context.Background()))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	err := acquireLease(ctx, testLease(t, st), 5*time.Millisecond, zap.NewNop())
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// Without the key the provider has to start anyway.
func TestOpenOperatorState_IsOptional(t *testing.T) {
	st, closeFn, err := openOperatorState("https://omni.example.com", truenasclient.NewSecretString(""), zap.NewNop())
	require.NoError(t, err)
	assert.Nil(t, st)
	closeFn()
}
