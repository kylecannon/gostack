package stepfunctions

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// Test_timersClose drops the callbacks pending when the heap closes, and
// arms none afterwards: a Wait started after a shutdown never fires.
func Test_timersClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fired atomic.Int32

		ts := &timers{}
		cancel := ts.After(time.Hour, func() { fired.Add(1) })

		ts.close()

		// A cancel called after the close finds its entry gone.
		cancel()

		late := ts.After(time.Minute, func() { fired.Add(1) })
		late()

		ts.After(time.Minute, func() { fired.Add(1) })

		time.Sleep(2 * time.Hour)
		synctest.Wait()

		require.Zero(t, fired.Load())
		require.Empty(t, ts.entries)
	})
}

// Test_timersFireBeforeClose is the control: an open heap does call back.
func Test_timersFireBeforeClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var fired atomic.Int32

		ts := &timers{}
		ts.After(time.Minute, func() { fired.Add(1) })

		time.Sleep(time.Hour)
		synctest.Wait()

		require.Equal(t, int32(1), fired.Load())
		ts.close()
	})
}
