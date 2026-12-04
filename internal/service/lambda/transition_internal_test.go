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
