package asl

import (
	"math"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// Test_mapRunEndsWithItsExecution reads a distributed Map state's run as
// ABORTED once a sibling branch's Fail cancelled the state and ended the
// execution: nothing in the run failed.
func Test_mapRunEndsWithItsExecution(t *testing.T) {
	const definition = `{"StartAt":"Par","States":{"Par":{"Type":"Parallel","End":true,"Branches":[
		{"StartAt":"M","States":{"M":{"Type":"Map","End":true,"ItemProcessor":{"ProcessorConfig":
			{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"W","States":{
				"W":{"Type":"Wait","Seconds":3600,"End":true}}}}}},
		{"StartAt":"F","States":{"F":{"Type":"Fail","Error":"E"}}}]}}}`

	x := runHost(t, definition, `[1,2]`, fakeHost{})

	require.Equal(t, StatusFailed, x.Result().Status)

	runs := x.MapRuns()
	require.Len(t, runs, 1)
	require.Equal(t, MapRunAborted, runs[0].Status)
	require.False(t, runs[0].Stop.IsZero())
}

// Test_mapRunAbortedByStop reads the run of a distributed Map state as
// ABORTED once the execution was stopped.
func Test_mapRunAbortedByStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := run(t, distributedMap(``, `"P":{"Type":"Wait","Seconds":3600,"End":true}`), `[1,2]`, nil)
		synctest.Wait()

		require.True(t, x.Stop(nil, nil, time.Now()))
		<-x.Done()

		r := x.MapRuns()[0]
		require.Equal(t, MapRunAborted, r.Status)
		require.Equal(t, MapRunCounts{Aborted: 2, Total: 2}, r.Items)
		require.Equal(t, MapRunCounts{Aborted: 2, Total: 2}, r.Executions)
	})
}

// Test_inlineMapInItemIsMuted leaves the events of an inline Map inside a
// distributed item out of the execution's history, and fails the item, not
// the execution, when a loop in it reaches the item's history limit.
func Test_inlineMapInItemIsMuted(t *testing.T) {
	const inner = `"P":{"Type":"Map","End":true,"ItemProcessor":{"ProcessorConfig":{"Mode":"INLINE"},"StartAt":"L",
		"States":{"L":{"Type":"Pass","Next":"L"}}}}`

	x := runHost(t, distributedMap(`"ToleratedFailureCount":1,`, inner), `[[1]]`, fakeHost{})

	r := x.Result()
	require.Equal(t, StatusSucceeded, r.Status, "%v", r.Cause)
	require.Equal(t, `[null]`, Compact(r.Output))
	require.Equal(t, MapRunCounts{Failed: 1, Total: 1}, x.MapRuns()[0].Items)
	require.Len(t, x.History(), 8)
}

// Test_inlineMapStopsAtHistoryLimit opens no more items of an inline Map once
// the history is full.
func Test_inlineMapStopsAtHistoryLimit(t *testing.T) {
	const definition = `{"StartAt":"M","States":{"M":{"Type":"Map","End":true,"ItemProcessor":{
		"ProcessorConfig":{"Mode":"INLINE"},"StartAt":"I","States":{"I":{"Type":"Pass","End":true}}}}}}`

	const items = 20_000

	input := make([]any, items)
	for i := range input {
		input[i] = int64(i)
	}

	x := runHost(t, definition, Compact(input), fakeHost{})

	require.Equal(t, StatusFailed, x.Result().Status)
	require.Equal(t, historyFullCause, *x.Result().Cause)

	x.mu.Lock()
	defer x.mu.Unlock()

	require.Less(t, x.opened, items/2)
}

// Test_itemRetryWithoutDelayHitsItemLimit fails a distributed Map item whose
// retries draw a zero delay, once its events reach the item's limit.
func Test_itemRetryWithoutDelayHitsItemLimit(t *testing.T) {
	drawn := randFloat
	randFloat = func() float64 { return 0 }

	t.Cleanup(func() { randFloat = drawn })

	const task = `"P":{"Type":"Task","Resource":"arn:aws:states:::x","End":true,
		"Retry":[{"ErrorEquals":["States.ALL"],"MaxAttempts":99999999,"JitterStrategy":"FULL"}]}`

	// Unfixed, the retries never meet the item's limit: the task gives up
	// after more calls than the limit has events, so the run still ends.
	calls := 0
	failsUntilLimit := func(*TaskCall) (any, *Failure) {
		calls++
		if calls > historyLimit {
			return "ok", nil
		}

		return alwaysFails(nil)
	}

	x := runHost(t, distributedMap(`"ToleratedFailureCount":1,`, task), `[1]`, fakeHost{task: failsUntilLimit})

	require.Equal(t, StatusSucceeded, x.Result().Status)
	require.Equal(t, MapRunCounts{Failed: 1, Total: 1}, x.MapRuns()[0].Items)
}

// Test_mapWorkerCap runs a Map state's items MaxConcurrency at a time.
func Test_mapWorkerCap(t *testing.T) {
	for name, definition := range map[string]string{
		"inline": `{"StartAt":"M","States":{"M":{"Type":"Map","End":true,"MaxConcurrency":2,"ItemProcessor":{
			"ProcessorConfig":{"Mode":"INLINE"},"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":10,"End":true}}}}}}`,
		"distributed": distributedMap(`"MaxConcurrency":2,`, `"P":{"Type":"Wait","Seconds":10,"End":true}`),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				begun := time.Now()
				x := run(t, definition, `[1,2,3,4]`, nil)
				<-x.Done()

				require.Equal(t, StatusSucceeded, x.Result().Status)
				require.Equal(t, 20*time.Second, time.Since(begun))
			})
		})
	}
}

// timedHost counts the timers it handed out that were neither fired nor
// stopped.
type timedHost struct {
	fakeHost

	mu      sync.Mutex
	pending int
}

func (h *timedHost) After(d time.Duration, fn func()) func() {
	h.mu.Lock()
	h.pending++
	h.mu.Unlock()

	var once sync.Once

	settle := func() {
		once.Do(func() {
			h.mu.Lock()
			h.pending--
			h.mu.Unlock()
		})
	}

	timer := time.AfterFunc(d, func() {
		settle()
		fn()
	})

	return func() {
		timer.Stop()
		settle()
	}
}

// Test_endStopsParkedTimers stops the timers of an execution that ended while
// a branch was parked, here by a fault of the interpreter.
func Test_endStopsParkedTimers(t *testing.T) {
	const definition = `{"StartAt":"Par","States":{"Par":{"Type":"Parallel","End":true,"Branches":[
		{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":3600,"End":true}}},
		{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::x","End":true}}}]}}}`

	host := &timedHost{fakeHost{task: func(*TaskCall) (any, *Failure) { panic("boom") }}, sync.Mutex{}, 0}
	x := runHost(t, definition, `{}`, host)

	require.Equal(t, StatusFailed, x.Result().Status)

	host.mu.Lock()
	defer host.mu.Unlock()

	require.Zero(t, host.pending)
}

// Test_mapRunEndsWhenItsStateIsCancelled ends the run of a distributed Map
// state the moment a sibling branch's failure cancels the state, though a
// Catch lets the execution go on, and counts its items as aborted. Nothing in
// the run failed, so it reads ABORTED.
func Test_mapRunEndsWhenItsStateIsCancelled(t *testing.T) {
	const definition = `{"StartAt":"Par","States":{"Par":{"Type":"Parallel","Next":"After",
		"Catch":[{"ErrorEquals":["States.ALL"],"Next":"After"}],"Branches":[
		{"StartAt":"M","States":{"M":{"Type":"Map","End":true,"ItemProcessor":{"ProcessorConfig":
			{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"W","States":{
				"W":{"Type":"Wait","Seconds":3600,"End":true}}}}}},
		{"StartAt":"F","States":{"F":{"Type":"Fail","Error":"E"}}}]},
		"After":{"Type":"Wait","Seconds":3600,"End":true}}}`

	synctest.Test(t, func(t *testing.T) {
		x := run(t, definition, `[1,2]`, nil)
		synctest.Wait()

		select {
		case <-x.Done():
			t.Fatal("the execution ended")
		default:
		}

		r := x.MapRuns()[0]
		require.Equal(t, MapRunAborted, r.Status)
		require.False(t, r.Stop.IsZero())
		require.Equal(t, MapRunCounts{Aborted: 2, Total: 2}, r.Items)
		require.Equal(t, MapRunCounts{Aborted: 2, Total: 2}, r.Executions)

		require.True(t, x.Stop(nil, nil, time.Now()))
		<-x.Done()
	})
}

// Test_failedItemAbortsItsSiblings counts the items a failed item cancels as
// aborted, not running.
func Test_failedItemAbortsItsSiblings(t *testing.T) {
	const processor = `"P":{"Type":"Choice","Choices":[{"Variable":"$","NumericEquals":1,"Next":"F"}],"Default":"W"},
		"F":{"Type":"Fail","Error":"E"},"W":{"Type":"Wait","Seconds":3600,"End":true}`

	synctest.Test(t, func(t *testing.T) {
		x := run(t, distributedMap(``, processor), `[2,1]`, nil)
		<-x.Done()

		r := x.MapRuns()[0]
		require.Equal(t, MapRunFailed, r.Status)
		require.Equal(t, MapRunCounts{Aborted: 1, Failed: 1, Total: 2}, r.Items)
		require.Equal(t, MapRunCounts{Aborted: 1, Failed: 1, Total: 2}, r.Executions)
	})
}

// Test_endMapRuns ends the runs an execution leaves running, and only those:
// ABORTED when it was stopped, FAILED otherwise, their items aborted.
func Test_endMapRuns(t *testing.T) {
	now := time.Now()
	running := MapRunCounts{Running: 2, Total: 2}

	for name, tc := range map[string]struct {
		giveHalt halt
		want     string
	}{
		"stopped": {haltStopped, MapRunAborted},
		"failed":  {haltNone, MapRunFailed},
	} {
		t.Run(name, func(t *testing.T) {
			live := &MapRun{Status: MapRunRunning, Items: running, Executions: running}
			done := &MapRun{Status: MapRunSucceeded, Items: MapRunCounts{Succeeded: 2, Total: 2}}
			x := &Execution{
				halt: tc.giveHalt, mapRuns: []*MapRun{live, done}, going: map[string]*mapRun{"live": {rec: live}},
			}

			x.endMapRuns(now)

			require.Equal(t, tc.want, live.Status)
			require.Equal(t, now, live.Stop)
			require.Equal(t, MapRunCounts{Aborted: 2, Total: 2}, live.Items)
			require.Equal(t, MapRunCounts{Aborted: 2, Total: 2}, live.Executions)
			require.Equal(t, MapRunSucceeded, done.Status)
			require.True(t, done.Stop.IsZero())
		})
	}
}

// Test_workerCount hands out no more workers than items, whatever
// MaxConcurrency is.
func Test_workerCount(t *testing.T) {
	for name, tc := range map[string]struct {
		giveItems int
		giveMax   int64
		want      int
	}{
		"no limit":            {3, 0, 3},
		"below the items":     {4, 2, 2},
		"above the items":     {2, 5, 2},
		"the largest integer": {2, math.MaxInt64, 2},
		"a huge int64":        {2, 4_000_000_000_000_000_000, 2},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, workerCount(tc.giveItems, tc.giveMax))
		})
	}
}
