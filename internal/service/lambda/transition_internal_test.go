package lambda

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// newTransitions is an empty set of transitions.
func newTransitions() *transitions {
	return &transitions{armed: map[*time.Timer]func(){}}
}

// TestTransitionRunsWhenItsDelayEnds: an armed transition runs once its
// delay has passed on the clock, and not before.
func TestTransitionRunsWhenItsDelayEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := newTransitions()

		var ran atomic.Int32

		tr.arm(time.Minute, func() { ran.Add(1) })

		time.Sleep(time.Minute - time.Nanosecond)
		synctest.Wait()
		require.Zero(t, ran.Load(), "the transition ran before its delay ended")

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		require.Equal(t, int32(1), ran.Load())
		require.Empty(t, tr.armed, "a transition that ran is no longer armed")

		tr.stop(t.Context())
	})
}

// TestStoppedTransitionsNeverRun: stop drops every armed transition, and
// nothing armed after it runs.
func TestStoppedTransitionsNeverRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := newTransitions()

		var ran atomic.Int32

		tr.arm(time.Minute, func() { ran.Add(1) })
		tr.stop(t.Context())
		tr.arm(time.Minute, func() { ran.Add(1) })

		time.Sleep(time.Hour)
		synctest.Wait()
		require.Zero(t, ran.Load())
	})
}

// TestFireRunsArmedTransitionsNow: fire runs each armed transition at once,
// and its timer does not run it again.
func TestFireRunsArmedTransitionsNow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := newTransitions()

		var ran atomic.Int32

		tr.arm(time.Minute, func() { ran.Add(1) })
		tr.arm(time.Hour, func() { ran.Add(1) })
		tr.fire()
		require.Equal(t, int32(2), ran.Load())

		time.Sleep(2 * time.Hour)
		synctest.Wait()
		require.Equal(t, int32(2), ran.Load(), "a fired transition ran again")

		// stop returns at once: no callback is counted as running.
		tr.stop(t.Context())
	})
}

// TestFireRunsATransitionWhoseTimerHasRunOut: a timer that ran out and whose
// callback has not yet taken the lock can no longer be stopped. fire runs its
// function all the same, and the callback, finding it disarmed, runs nothing.
// Dropping it instead left the version in transition for good.
func TestFireRunsATransitionWhoseTimerHasRunOut(t *testing.T) {
	tr := newTransitions()

	var ran atomic.Int32

	// A timer Stop reports as already gone, as one whose callback started.
	gone := time.AfterFunc(time.Hour, func() {})
	gone.Stop()
	tr.armed[gone] = func() { ran.Add(1) }

	tr.fire()
	require.Equal(t, int32(1), ran.Load())
	require.Empty(t, tr.armed)
}

// TestSettleAllWithRunningTimers: transitions of a short delay, some of whose
// timers run out while fire works, each run exactly once.
func TestSettleAllWithRunningTimers(t *testing.T) {
	tr := newTransitions()

	var ran atomic.Int32

	const n = 200

	for range n {
		tr.arm(time.Microsecond, func() { ran.Add(1) })
	}

	tr.fire()
	tr.stop(t.Context())
	require.Equal(t, int32(n), ran.Load())
}
