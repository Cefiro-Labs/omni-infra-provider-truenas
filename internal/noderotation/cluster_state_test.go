package noderotation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/omni/client/api/omni/specs"
	infraresources "github.com/siderolabs/omni/client/pkg/omni/resources/infra"
	"github.com/siderolabs/omni/client/pkg/omni/resources/omni"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

const (
	oldSpec = `{"cpu":2}`
	newSpec = `{"cpu":4}`

	provisioned = specs.MachineRequestStatusSpec_PROVISIONED
)

// rotationFixture is a set of class "workers" whose spec changed from oldSpec
// to newSpec.
type rotationFixture struct {
	t      *testing.T
	st     state.State
	disc   *Discoverer
	engine *Engine
}

func newRotationFixture(t *testing.T, strategy Strategy, count uint32) *rotationFixture {
	t.Helper()

	st := newInMemState(t)
	ann := rotationOptedInAnnotations()
	ann[AnnotationStrategy] = string(strategy)
	seedClass(t, st, "workers", newSpec, ann)
	seedSet(t, st, "ms-workers", "workers", count, false)

	f := &rotationFixture{
		t:      t,
		st:     st,
		disc:   NewDiscoverer(st, testCluster, testProviderID, zaptest.NewLogger(t)),
		engine: NewEngine(st, zaptest.NewLogger(t)).WithClock(func() time.Time { return time.Unix(1000, 0) }),
	}

	class, err := generationFromMachineClass(f.class())
	require.NoError(t, err)
	stampGenerationOnClass(t, st, "workers", class)

	return f
}

func (f *rotationFixture) class() *omni.MachineClass {
	f.t.Helper()

	mc, err := safe.StateGetByID[*omni.MachineClass](context.Background(), f.st, "workers")
	require.NoError(f.t, err)

	return mc
}

func (f *rotationFixture) set() *omni.MachineSet {
	f.t.Helper()

	ms, err := safe.StateGetByID[*omni.MachineSet](context.Background(), f.st, "ms-workers")
	require.NoError(f.t, err)

	return ms
}

func (f *rotationFixture) count() int {
	f.t.Helper()

	return int(f.set().TypedSpec().Value.GetMachineAllocation().GetMachineCount())
}

func (f *rotationFixture) plan() Decision {
	f.t.Helper()

	candidates, err := f.disc.Discover(context.Background())
	require.NoError(f.t, err)
	require.Len(f.t, candidates, 1)

	return f.engine.Plan(&candidates[0])
}

// step plans, checks the action and executes it.
func (f *rotationFixture) step(action string) Decision {
	f.t.Helper()

	d := f.plan()
	require.Equal(f.t, action, d.Action, "reason: %s", d.Reason)
	require.NoError(f.t, f.engine.Execute(context.Background(), d))

	return d
}

func (f *rotationFixture) nodePhase(requestID string) resource.Phase {
	f.t.Helper()

	node, err := safe.StateGetByID[*omni.MachineSetNode](context.Background(), f.st, machineOf(requestID))
	require.NoError(f.t, err)

	return node.Metadata().Phase()
}

// remove plays Omni finishing the removal of a machine.
func (f *rotationFixture) remove(requestID string) {
	f.t.Helper()

	for _, md := range []resource.Pointer{
		infraresources.NewMachineRequest(requestID).Metadata(),
		infraresources.NewMachineRequestStatus(requestID).Metadata(),
		omni.NewMachineSetNode(machineOf(requestID), omni.NewMachineSet("ms-workers")).Metadata(),
		omni.NewClusterMachineStatus(machineOf(requestID)).Metadata(),
	} {
		require.NoError(f.t, f.st.TeardownAndDestroy(context.Background(), md))
	}
}

func (f *rotationFixture) lock(requestID string) {
	f.t.Helper()

	_, err := safe.StateUpdateWithConflicts(context.Background(), f.st,
		omni.NewMachineSetNode(machineOf(requestID), omni.NewMachineSet("ms-workers")).Metadata(),
		func(node *omni.MachineSetNode) error {
			node.Metadata().Annotations().Set(omni.MachineLocked, "")

			return nil
		})
	require.NoError(f.t, err)
}

func (f *rotationFixture) setClassSpec(providerData string) {
	f.t.Helper()

	_, err := safe.StateUpdateWithConflicts(context.Background(), f.st, omni.NewMachineClass("workers").Metadata(),
		func(mc *omni.MachineClass) error {
			mc.TypedSpec().Value.AutoProvision.ProviderData = providerData

			return nil
		})
	require.NoError(f.t, err)

	gen, err := generationFromMachineClass(f.class())
	require.NoError(f.t, err)
	stampGenerationOnClass(f.t, f.st, "workers", gen)
}

// A started VM is not a working node. Going on to the next machine before the
// replacement joined could take the whole set down one by one.
func TestInPlace_WaitsForTheNodeNotTheVM(t *testing.T) {
	t.Parallel()

	f := newRotationFixture(t, StrategyInPlace, 3)
	seedRequest(t, f.st, "fresh", "ms-workers", newSpec, provisioned)
	seedRequest(t, f.st, "stale-1", "ms-workers", oldSpec, provisioned)
	seedRequest(t, f.st, "stale-2", "ms-workers", oldSpec, provisioned)

	setReady(t, f.st, "fresh", false)

	d := f.plan()
	assert.Equal(t, ActionWaitingForReady, d.Action, "reason: %s", d.Reason)

	setReady(t, f.st, "fresh", true)
	assert.Equal(t, "stale-1", f.step(ActionTeardownStale).TargetRequestID)
}

// Right after a teardown Omni has not created the replacement yet, and nothing
// is provisioning. That must not look like a settled set.
func TestInPlace_WaitsForTheReplacementToExist(t *testing.T) {
	t.Parallel()

	f := newRotationFixture(t, StrategyInPlace, 3)
	seedRequest(t, f.st, "stale-1", "ms-workers", oldSpec, provisioned)
	seedRequest(t, f.st, "stale-2", "ms-workers", oldSpec, provisioned)
	seedRequest(t, f.st, "stale-3", "ms-workers", oldSpec, provisioned)

	f.step(ActionTeardownStale)

	d := f.plan()
	assert.Equal(t, ActionWaitingForTeardown, d.Action, "reason: %s", d.Reason)

	f.remove("stale-1")

	d = f.plan()
	assert.Equal(t, ActionWaitingForReady, d.Action, "reason: %s", d.Reason)
}

// A broken stale machine goes first: replacing it costs no capacity.
func TestInPlace_PrefersTheMachineThatIsDown(t *testing.T) {
	t.Parallel()

	f := newRotationFixture(t, StrategyInPlace, 3)
	seedRequest(t, f.st, "stale-1", "ms-workers", oldSpec, provisioned)
	seedRequest(t, f.st, "stale-2", "ms-workers", oldSpec, provisioned)
	seedRequest(t, f.st, "stale-3", "ms-workers", oldSpec, provisioned)

	setReady(t, f.st, "stale-2", false)

	assert.Equal(t, "stale-2", f.plan().TargetRequestID)
}

func TestRotation_LeavesLockedMachinesAlone(t *testing.T) {
	t.Parallel()

	for _, strategy := range []Strategy{StrategyInPlace, StrategySurge} {
		t.Run(string(strategy), func(t *testing.T) {
			t.Parallel()

			f := newRotationFixture(t, strategy, 2)
			seedRequest(t, f.st, "stale-1", "ms-workers", oldSpec, provisioned)
			seedRequest(t, f.st, "stale-2", "ms-workers", oldSpec, provisioned)

			f.lock("stale-1")

			d := f.plan()
			assert.NotContains(t, d.Reason, "stale-1")
			assert.Contains(t, d.Reason, "stale-2")

			f.lock("stale-2")

			d = f.plan()
			assert.Equal(t, ActionNone, d.Action, "reason: %s", d.Reason)
		})
	}
}

// Omni copies the class into the MachineRequestSet with a delay. Requests it
// creates in the meantime still have the old spec; replacing them would go on
// forever.
func TestDiscover_ComparesWithWhatOmniCreates(t *testing.T) {
	t.Parallel()

	f := newRotationFixture(t, StrategyInPlace, 2)
	seedRequest(t, f.st, "a", "ms-workers", oldSpec, provisioned)
	seedRequest(t, f.st, "b", "ms-workers", oldSpec, provisioned)

	requestSet := omni.NewMachineRequestSet("ms-workers")
	requestSet.TypedSpec().Value.ProviderData = oldSpec
	require.NoError(t, f.st.Create(context.Background(), requestSet))

	d := f.plan()
	assert.Equal(t, ActionNone, d.Action, "reason: %s", d.Reason)

	_, err := safe.StateUpdateWithConflicts(context.Background(), f.st, requestSet.Metadata(), func(mrs *omni.MachineRequestSet) error {
		mrs.TypedSpec().Value.ProviderData = newSpec

		return nil
	})
	require.NoError(t, err)

	d = f.plan()
	assert.Equal(t, ActionTeardownStale, d.Action, "reason: %s", d.Reason)
}

func TestDiscover_SkipsALockedCluster(t *testing.T) {
	t.Parallel()

	f := newRotationFixture(t, StrategyInPlace, 2)
	seedRequest(t, f.st, "a", "ms-workers", oldSpec, provisioned)
	seedRequest(t, f.st, "b", "ms-workers", oldSpec, provisioned)

	cluster := omni.NewCluster(testCluster)
	cluster.Metadata().Annotations().Set(omni.ClusterLocked, "")
	require.NoError(t, f.st.Create(context.Background(), cluster))

	candidates, err := f.disc.Discover(context.Background())
	require.NoError(t, err)
	assert.Empty(t, candidates)
}

func TestDiscover_SkipsClassesOfOtherProviders(t *testing.T) {
	t.Parallel()

	f := newRotationFixture(t, StrategyInPlace, 2)

	_, err := safe.StateUpdateWithConflicts(context.Background(), f.st, omni.NewMachineClass("workers").Metadata(),
		func(mc *omni.MachineClass) error {
			mc.TypedSpec().Value.AutoProvision.ProviderId = "proxmox"

			return nil
		})
	require.NoError(t, err)

	candidates, err := f.disc.Discover(context.Background())
	require.NoError(t, err)
	assert.Empty(t, candidates)
}

// failingState fails to list one resource type.
type failingState struct {
	state.State
	listFails resource.Type
}

func (s failingState) List(ctx context.Context, kind resource.Kind, opts ...state.ListOption) (resource.List, error) {
	if kind.Type() == s.listFails {
		return resource.List{}, errors.New("unavailable")
	}

	return s.State.List(ctx, kind, opts...)
}

// Without knowing which machines are ready, locked or leaving there is no safe
// choice to make.
func TestDiscover_FailsWithoutAFullView(t *testing.T) {
	t.Parallel()

	for _, resourceType := range []resource.Type{
		infraresources.MachineRequestStatusType,
		omni.ClusterMachineStatusType,
		omni.MachineSetNodeType,
		omni.MachineRequestSetType,
	} {
		t.Run(resourceType, func(t *testing.T) {
			t.Parallel()

			f := newRotationFixture(t, StrategyInPlace, 2)
			seedRequest(t, f.st, "a", "ms-workers", oldSpec, provisioned)
			seedRequest(t, f.st, "b", "ms-workers", oldSpec, provisioned)

			disc := NewDiscoverer(failingState{f.st, resourceType}, testCluster, testProviderID, zaptest.NewLogger(t))

			_, err := disc.Discover(context.Background())
			require.Error(t, err)
		})
	}
}

// The stale machine itself is removed, instead of hoping that Omni's
// scale-down picks it.
func TestSurge_RemovesTheStaleMachineByName(t *testing.T) {
	t.Parallel()

	f := newRotationFixture(t, StrategySurge, 2)
	seedRequest(t, f.st, "old-but-fresh", "ms-workers", newSpec, provisioned)
	seedRequest(t, f.st, "stale", "ms-workers", oldSpec, provisioned)

	f.step(ActionSurgeUp)
	require.Equal(t, 3, f.count())

	seedRequest(t, f.st, "new", "ms-workers", newSpec, specs.MachineRequestStatusSpec_PROVISIONING)

	// The VM runs, the node has not joined yet.
	d := f.plan()
	require.Equal(t, ActionWaitingForReady, d.Action, "reason: %s", d.Reason)

	setReady(t, f.st, "new", true)

	d = f.step(ActionSurgeDown)
	assert.Equal(t, "stale", d.TargetRequestID)
	assert.Equal(t, resource.PhaseTearingDown, f.nodePhase("stale"))
	assert.Equal(t, resource.PhaseRunning, f.nodePhase("old-but-fresh"))
	assert.Equal(t, 2, f.count())

	d = f.plan()
	require.Equal(t, ActionWaitingForTeardown, d.Action, "reason: %s", d.Reason)

	f.remove("stale")
	f.step(ActionSurgeCycleComplete)

	d = f.plan()
	assert.Equal(t, ActionNone, d.Action, "reason: %s", d.Reason)
}

// The reconciler can stop between removing the machine and lowering the count.
// The next one must lower the count and not remove a second machine.
func TestSurge_ResumesAfterACrashBetweenTheTwoWrites(t *testing.T) {
	t.Parallel()

	f := newRotationFixture(t, StrategySurge, 2)
	seedRequest(t, f.st, "stale-1", "ms-workers", oldSpec, provisioned)
	seedRequest(t, f.st, "stale-2", "ms-workers", oldSpec, provisioned)

	f.step(ActionSurgeUp)
	seedRequest(t, f.st, "new", "ms-workers", newSpec, provisioned)

	d := f.plan()
	require.Equal(t, ActionSurgeDown, d.Action, "reason: %s", d.Reason)
	require.NoError(t, f.engine.removeMachine(context.Background(), "ms-workers", d.TargetMachineID))
	require.Equal(t, 3, f.count())

	d = f.step(ActionSurgeDown)
	assert.Empty(t, d.TargetMachineID)
	assert.Equal(t, 2, f.count())
	assert.Equal(t, resource.PhaseTearingDown, f.nodePhase("stale-1"))
	assert.Equal(t, resource.PhaseRunning, f.nodePhase("stale-2"))
}

// Changing the class again while the new machine starts makes that one stale
// too. Waiting for a fresh machine would never end.
func TestSurge_ClassChangesAgainDuringTheCycle(t *testing.T) {
	t.Parallel()

	f := newRotationFixture(t, StrategySurge, 2)
	seedRequest(t, f.st, "stale-1", "ms-workers", oldSpec, provisioned)
	seedRequest(t, f.st, "stale-2", "ms-workers", oldSpec, provisioned)

	f.step(ActionSurgeUp)
	seedRequest(t, f.st, "new", "ms-workers", newSpec, specs.MachineRequestStatusSpec_PROVISIONING)

	f.setClassSpec(`{"cpu":8}`)

	// The half-started machine goes, the two working ones stay.
	assert.Equal(t, "new", f.step(ActionSurgeDown).TargetRequestID)
	assert.Equal(t, 2, f.count())
}

// Changing the class back makes the added machine the stale one.
func TestSurge_ClassIsChangedBackDuringTheCycle(t *testing.T) {
	t.Parallel()

	f := newRotationFixture(t, StrategySurge, 2)
	seedRequest(t, f.st, "a", "ms-workers", oldSpec, provisioned)
	seedRequest(t, f.st, "b", "ms-workers", oldSpec, provisioned)

	f.step(ActionSurgeUp)
	seedRequest(t, f.st, "new", "ms-workers", newSpec, provisioned)

	f.setClassSpec(oldSpec)

	assert.Equal(t, "new", f.step(ActionSurgeDown).TargetRequestID)
}

// An operator who resizes the set between Plan and Execute keeps their count.
func TestSurge_DoesNotOverwriteAConcurrentResize(t *testing.T) {
	t.Parallel()

	f := newRotationFixture(t, StrategySurge, 2)
	seedRequest(t, f.st, "stale-1", "ms-workers", oldSpec, provisioned)
	seedRequest(t, f.st, "stale-2", "ms-workers", oldSpec, provisioned)

	d := f.plan()
	require.Equal(t, ActionSurgeUp, d.Action, "reason: %s", d.Reason)

	setMachineCount(t, f.st, "ms-workers", 5)

	require.Error(t, f.engine.Execute(context.Background(), d))
	assert.Equal(t, 5, f.count())

	_, inCycle := f.set().Metadata().Annotations().Get(AnnotationSurgePhase)
	assert.False(t, inCycle)
}

// Removing a machine is checked against the live state, not the plan's.
func TestRemoveMachine_RefusesWhatChanged(t *testing.T) {
	t.Parallel()

	f := newRotationFixture(t, StrategySurge, 2)
	seedRequest(t, f.st, "stale", "ms-workers", oldSpec, provisioned)

	require.ErrorContains(t, f.engine.removeMachine(context.Background(), "ms-other", machineOf("stale")), "belongs to machine set")

	f.lock("stale")

	require.ErrorContains(t, f.engine.removeMachine(context.Background(), "ms-workers", machineOf("stale")), "locked")
	assert.Equal(t, resource.PhaseRunning, f.nodePhase("stale"))

	// Already gone, or never joined: nothing to do.
	require.NoError(t, f.engine.removeMachine(context.Background(), "ms-workers", "missing"))
	require.NoError(t, f.engine.removeMachine(context.Background(), "ms-workers", ""))
}
