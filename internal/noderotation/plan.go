package noderotation

import (
	"fmt"
	"time"
)

// Plan inspects a Candidate and decides what action to take this tick
// without performing any state writes. Pure function over the
// Candidate + clock.
func (e *Engine) Plan(c *Candidate) Decision {
	if c == nil {
		return Decision{Reason: "nil candidate"}
	}

	d := Decision{Candidate: c}

	// Snapshot the clock once per Plan call. Lock check + surge-cycle
	// start timestamp + cycle-complete duration calc all use the same
	// `now`, so a per-call vDSO call is enough.
	now := e.now()

	// Stamp generation if the class doesn't carry one yet, or carries
	// the wrong one (operator hand-edit, prior reconciler crash). This
	// is a metadata-only write — never touches a Machine. Done before
	// the lock check so operators see the class-generation update
	// promptly even if a prior surge cycle's lock is still draining.
	if existing, _ := c.MachineClass.Metadata().Annotations().Get(AnnotationClassGeneration); existing != c.ClassGeneration {
		d.Action = ActionStampGeneration
		d.PreviousGeneration = existing
		d.Reason = fmt.Sprintf("class-generation annotation %q != computed %q", existing, c.ClassGeneration)

		return d
	}

	// Foreign lock check: if the lock is held but no surge phase is
	// in flight and the strategy is in-place, another reconciler is
	// taking an in-place step. Defer.
	if c.HasActiveLock(now, e.lockTTL) {
		if _, hasPhase := c.SurgePhase(); !hasPhase {
			d.Action = ActionLockedByPriorStep
			d.Reason = "rotation-state lock not yet expired; deferring step"

			return d
		}
		// Lock + surge phase present: that's our own cycle, fall
		// through to the surge state machine which knows how to
		// refresh the lock on its own ticks.
	}

	stale := c.StaleRequests()

	switch c.Config.Strategy {
	case StrategyInPlace:
		return e.planInPlace(c, stale, d)
	case StrategySurge:
		return e.planSurge(c, stale, d, now)
	default:
		d.Action = ActionNone
		d.Reason = fmt.Sprintf("unknown strategy %q (parse should have rejected this)", c.Config.Strategy)

		return d
	}
}

// planInPlace decides the next step for an in-place candidate. CP role
// is refused at parse time, so this only runs for worker sets.
func (e *Engine) planInPlace(c *Candidate, stale []RequestStatus, d Decision) Decision {
	victim, ok := pickVictim(stale)
	if !ok {
		d.Action = ActionNone
		d.Reason = nothingToRotate(c, stale)

		return d
	}

	if waiting, action, reason := unsettled(c); waiting {
		d.Action = action
		d.Reason = reason

		return d
	}

	if healthy, below := belowFloor(c, victim); below {
		d.Action = ActionMinHealthyFloor
		d.Reason = fmt.Sprintf("teardown would leave %d healthy, below min-healthy=%d; scale the MachineSet up or lower %s",
			healthy, c.Config.MinHealthy, AnnotationMinHealthy)

		return d
	}

	d.Action = ActionTeardownStale
	d.Reason = fmt.Sprintf("in-place: tearing down stale request %q; Omni replaces it with one at the current generation",
		victim.Request.Metadata().ID())
	d.TargetRequestID = victim.Request.Metadata().ID()
	d.TargetMachineID = victim.MachineID

	return d
}

// planSurge decides the next step for a surge candidate. Three states:
//
//	idle      — no surge in flight. Stale present → SurgeUp.
//	wait-up   — count raised, waiting for the new machine → SurgeDown when it is ready.
//	wait-down — stale machine removed and count restored, waiting for it to be gone.
//
// The engine names the machine to remove instead of leaving the choice to
// Omni's scale-down. That one prefers machines without a status, then
// disconnected ones, then the oldest — which with a disconnected fresh machine
// or a locked old one is not the stale machine.
func (e *Engine) planSurge(c *Candidate, stale []RequestStatus, d Decision, now time.Time) Decision {
	phase, hasPhase := c.SurgePhase()
	if !hasPhase {
		return e.planSurgeStart(c, stale, d, now)
	}

	switch phase.Phase {
	case SurgePhaseWaitUp:
		return e.planSurgeWaitUp(c, stale, d, phase)
	case SurgePhaseWaitDown:
		return e.planSurgeWaitDown(c, stale, d, phase, now)
	default:
		// Defensive — parseSurgePhaseAnnotation should reject anything
		// else.
		d.Action = ActionSurgeAborted
		d.AbortKind = AbortKindUnknownPhase
		d.Reason = fmt.Sprintf("unknown surge phase %q", phase.Phase)

		return d
	}
}

func (e *Engine) planSurgeStart(c *Candidate, stale []RequestStatus, d Decision, now time.Time) Decision {
	victim, ok := pickVictim(stale)
	if !ok {
		d.Action = ActionNone
		d.Reason = nothingToRotate(c, stale)

		return d
	}

	if waiting, action, reason := unsettled(c); waiting {
		d.Action = action
		d.Reason = reason

		return d
	}

	// Surge adds a machine before it removes one, so it never goes below the
	// current number. It still does not start on a set that is already short.
	if healthy := c.HealthyCount(); healthy < c.Config.MinHealthy {
		d.Action = ActionMinHealthyFloor
		d.Reason = fmt.Sprintf("currently %d healthy, below min-healthy=%d; surge needs a healthy base before adding a machine",
			healthy, c.Config.MinHealthy)

		return d
	}

	d.Action = ActionSurgeUp
	d.Reason = fmt.Sprintf("starting surge cycle: raising MachineCount %d→%d to land a replacement for stale %q",
		c.MachineCount, c.MachineCount+1, victim.Request.Metadata().ID())
	d.surgeNext = SurgePhaseState{
		Phase:          SurgePhaseWaitUp,
		OriginalCount:  c.MachineCount,
		CycleStartedAt: now,
	}

	return d
}

// planSurgeWaitUp waits for the added machine and then removes a stale one.
func (e *Engine) planSurgeWaitUp(c *Candidate, stale []RequestStatus, d Decision, phase SurgePhaseState) Decision {
	// Someone else changed the count. Theirs wins: end the cycle and leave the
	// count alone.
	if c.MachineCount != phase.OriginalCount+1 {
		d.Action = ActionSurgeAborted
		d.AbortKind = AbortKindCountDriftWaitUp
		d.LiveCount = c.MachineCount
		d.ExpectedCount = phase.OriginalCount + 1
		d.Reason = fmt.Sprintf("wait-up: live MachineCount=%d but annotation expected %d (orig %d + 1) — aborting cycle, replanning next tick",
			c.MachineCount, phase.OriginalCount+1, phase.OriginalCount)

		return d
	}

	d.surgeNext = SurgePhaseState{
		Phase:          SurgePhaseWaitDown,
		OriginalCount:  phase.OriginalCount,
		CycleStartedAt: phase.CycleStartedAt,
	}

	// A stale machine is already on its way out: a previous run got as far as
	// removing it, but not to lowering the count. Until the count is lowered
	// Omni would fill the gap.
	for _, r := range stale {
		if r.Leaving {
			d.Action = ActionSurgeDown
			d.Reason = fmt.Sprintf("stale %q is already leaving; restoring MachineCount %d→%d",
				r.Request.Metadata().ID(), c.MachineCount, phase.OriginalCount)

			return d
		}
	}

	victim, ok := pickVictim(stale)
	if !ok {
		// The class was changed back, or an operator replaced or locked the
		// machines. Omni picks which one goes.
		d.Action = ActionSurgeDown
		d.Reason = fmt.Sprintf("%s; restoring MachineCount %d→%d", nothingToRotate(c, stale), c.MachineCount, phase.OriginalCount)

		return d
	}

	if waiting, action, reason := unsettled(c); waiting {
		d.Action = action
		d.Reason = "wait-up: " + reason

		return d
	}

	// Without any fresh machine here, the class changed again after the new
	// machine was created. That makes the new one stale too, and the cycle goes
	// on: the next one brings the latest configuration.
	if healthy, below := belowFloor(c, victim); below {
		d.Action = ActionMinHealthyFloor
		d.Reason = fmt.Sprintf("wait-up: removing %q would leave %d healthy, below min-healthy=%d",
			victim.Request.Metadata().ID(), healthy, c.Config.MinHealthy)

		return d
	}

	d.Action = ActionSurgeDown
	d.TargetRequestID = victim.Request.Metadata().ID()
	d.TargetMachineID = victim.MachineID
	d.Reason = fmt.Sprintf("surge replacement is ready (fresh=%d); removing stale %q and restoring MachineCount %d→%d",
		c.FreshCount(), victim.Request.Metadata().ID(), c.MachineCount, phase.OriginalCount)

	return d
}

// planSurgeWaitDown waits until the removed machine is gone.
func (e *Engine) planSurgeWaitDown(c *Candidate, stale []RequestStatus, d Decision, phase SurgePhaseState, now time.Time) Decision {
	if c.MachineCount != phase.OriginalCount {
		d.Action = ActionSurgeAborted
		d.AbortKind = AbortKindCountDriftWaitDown
		d.LiveCount = c.MachineCount
		d.ExpectedCount = phase.OriginalCount
		d.Reason = fmt.Sprintf("wait-down: live MachineCount=%d but annotation expected %d — aborting cycle, replanning next tick",
			c.MachineCount, phase.OriginalCount)

		return d
	}

	if leaving := countLeaving(c.Requests); leaving > 0 || len(c.Requests) > phase.OriginalCount {
		d.Action = ActionWaitingForTeardown
		d.Reason = fmt.Sprintf("wait-down: %d requests remain (%d leaving), expecting %d after teardown",
			len(c.Requests), leaving, phase.OriginalCount)

		return d
	}

	// Cycle complete. Clear annotation. Next tick will replan
	// from idle — if more stale remain, a new cycle begins.
	d.Action = ActionSurgeCycleComplete
	d.Reason = fmt.Sprintf("surge cycle done in %s; %d stale remaining for future cycles",
		now.Sub(phase.CycleStartedAt).Round(time.Second), len(stale))
	d.clearSurge = true

	return d
}

// pickVictim chooses the stale machine to replace: one that is not ready if
// there is any, because losing it costs nothing, otherwise the oldest. Locked
// machines are left alone. stale is sorted oldest-first.
func pickVictim(stale []RequestStatus) (RequestStatus, bool) {
	var (
		oldest RequestStatus
		found  bool
	)

	for _, r := range stale {
		if r.Locked || r.Leaving {
			continue
		}

		if !r.Ready {
			return r, true
		}

		if !found {
			oldest, found = r, true
		}
	}

	return oldest, found
}

func nothingToRotate(c *Candidate, stale []RequestStatus) string {
	if len(stale) == 0 {
		return fmt.Sprintf("all %d requests at generation %s", len(c.Requests), c.CurrentGeneration)
	}

	return fmt.Sprintf("the %d stale requests are locked or already leaving", len(stale))
}

// unsettled reports whether a previous change is still going through: Omni has
// not created or removed every machine yet, or a new machine is not up. The
// next machine has to wait for it.
func unsettled(c *Candidate) (waiting bool, action, reason string) {
	if leaving := countLeaving(c.Requests); leaving > 0 {
		return true, ActionWaitingForTeardown, fmt.Sprintf("%d machines are still leaving", leaving)
	}

	if len(c.Requests) > c.MachineCount {
		return true, ActionWaitingForTeardown, fmt.Sprintf("%d requests for a MachineCount of %d, waiting for Omni to remove the rest",
			len(c.Requests), c.MachineCount)
	}

	if len(c.Requests) < c.MachineCount {
		return true, ActionWaitingForReady, fmt.Sprintf("%d requests for a MachineCount of %d, waiting for Omni to create the rest",
			len(c.Requests), c.MachineCount)
	}

	for _, r := range c.Requests {
		if !r.Stale && !r.Ready {
			return true, ActionWaitingForReady, fmt.Sprintf("the node of new request %q is not ready yet (stage %s)",
				r.Request.Metadata().ID(), r.Stage)
		}
	}

	return false, ActionNone, ""
}

// belowFloor returns how many healthy machines remain without the victim, and
// whether that is fewer than the operator allows.
func belowFloor(c *Candidate, victim RequestStatus) (remaining int, below bool) {
	remaining = c.HealthyCount()
	if victim.healthy() {
		remaining--
	}

	return remaining, remaining < c.Config.MinHealthy
}

func countLeaving(reqs []RequestStatus) int {
	n := 0

	for _, r := range reqs {
		if r.Leaving {
			n++
		}
	}

	return n
}
