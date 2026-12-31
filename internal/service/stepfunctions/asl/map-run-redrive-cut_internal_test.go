package asl

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/stretchr/testify/require"
)

// These tests end a redriven map run in the ways that Test_redriveMapRun does
// not: from outside it, and between what it does.

const fourInput = `{"items":[0,1,2,3]}`

// openAll makes the children of the one map run of x that have not started
// start, and lets one at a time run from then on.
func openAll(t *testing.T, x *Execution) {
	t.Helper()

	arn := onlyRun(t, x).ARN
	require.True(t, x.UpdateMapRun(arn, MapRunUpdate{MaxConcurrency: new(int64(0))}))
	require.True(t, x.UpdateMapRun(arn, MapRunUpdate{MaxConcurrency: new(int64(1))}))
}

// A branch that fails beside the Map state cancels it while children wait to
// run again: they count as what they were, and run after the next redrive.
func Test_redriveCancelledWithChildrenWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		h.answer = (&answers{times: 2, id: "F", in: []string{"0"}}).answer

		x := startRedrivable(t, `{"StartAt":"P","States":{"P":{"Type":"Parallel","End":true,"Branches":[`+
			distributedWork(typStandard, `"MaxConcurrency":1,`, twoTasks)+`,
			{"StartAt":"F","States":{"F":{"Type":"Task","Resource":"arn:aws:states:::test:call",
				"Parameters":{"id":"F","in":0,"s":2.5},"OutputPath":"$.id","End":true}}}]}}}`, fourInput, h)
		time.Sleep(1900 * time.Millisecond)
		openAll(t, x)
		<-x.Done()

		r := onlyRun(t, x)
		require.Equal(t, MapRunAborted, r.Status)
		require.Equal(t, MapRunCounts{Succeeded: 1, ResultsWritten: 1, Aborted: 3, Total: 4}, r.Items)

		x = redrive(t, x)
		time.Sleep(2200 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, MapRunCounts{
			Succeeded: 2, ResultsWritten: 2, Running: 1, PendingRedrive: 1, Total: 4,
		}, onlyRun(t, x).Items)
		<-x.Done()

		r = onlyRun(t, x)
		require.Equal(t, MapRunAborted, r.Status)
		require.Equal(t, MapRunCounts{Succeeded: 2, ResultsWritten: 2, Aborted: 2, Total: 4}, r.Items)
		require.Equal(t, r.Items, r.Executions)

		x = redrive(t, x)
		require.Equal(t, `[[0,1,2,3],"F"]`, succeeded(t, x))

		for params, n := range h.finished() {
			require.Equal(t, 1, n, params)
		}
	})
}

// A stop that finds a redriven run before it has come back to the Map state
// leaves the map run and what is kept of its children as they were.
func Test_redriveStoppedBeforeTheMapState(t *testing.T) {
	waits := strings.Repeat(`{"StartAt":"X","States":{"X":{"Type":"Pass","Next":"Y"},
		"Y":{"Type":"Wait","Seconds":5,"End":true}}},`, stepBudget+6)

	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		cfg := redrivable(t, `{"StartAt":"P","States":{"P":{"Type":"Parallel","ResultSelector":{"d.$":"$[-1:]"},
			"End":true,"Branches":[`+waits+distributedWork(typStandard, `"MaxConcurrency":2,`, twoTasks)+`]}}}`, fourInput, h)

		// The first events of the redriven run come between its first turn, which
		// takes the Wait states, and the one that comes to the Map state.
		var (
			mu   sync.Mutex
			next *Execution
		)

		cfg.OnEvents = func([]*sfnapi.HistoryEvent) {
			mu.Lock()
			n := next
			next = nil
			mu.Unlock()

			if n != nil {
				haltNow(n)
			}
		}

		x := Start(cfg)

		time.Sleep(3500 * time.Millisecond)
		require.True(t, x.Stop(nil, nil, time.Now()))

		before := onlyRun(t, x)
		require.Equal(t, MapRunCounts{Succeeded: 2, ResultsWritten: 2, Aborted: 2, Total: 4}, before.Items)

		<-x.Done()
		mu.Lock()

		n := redrive(t, x)
		next = n

		mu.Unlock()
		<-n.Done()

		require.Equal(t, StatusAborted, n.Result().Status)
		require.Equal(t, 1, countType(n, "ExecutionRedriven"))
		require.Zero(t, countType(n, "MapRunRedriven"))
		require.Equal(t, before, onlyRun(t, n))

		n = redrive(t, n)
		require.JSONEq(t, `{"d":[[0,1,2,3]]}`, succeeded(t, n))
		require.Equal(t, int32(1), onlyRun(t, n).Redrives)

		for params, times := range h.finished() {
			require.Equal(t, 1, times, params)
		}
	})
}

// A Map state whose failure was caught is over: a redrive of a state after it
// leaves its map run alone.
func Test_redriveAfterACaughtMapRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		child := &answers{times: 1, id: "B", in: []string{"1"}}
		after := &answers{times: 1, id: "W", in: []string{"0"}}

		h := newWorkHost()
		h.answer = func(n int, params *Object) (any, *Failure) {
			if params.Value("id") == after.id {
				return after.answer(n, params)
			}

			return child.answer(n, params)
		}

		x := startRedrivable(t, `{"StartAt":"D","States":{`+
			distributedState(typStandard, `"Catch":[{"ErrorEquals":["States.ALL"],"Next":"W"}],`, twoTasks)+`,
			"W":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"id":"W","in":0},
				"OutputPath":"$.id","End":true}}}`, `{"items":[0,1]}`, h)
		time.Sleep(time.Second / 2)
		require.True(t, x.Stop(nil, nil, time.Now()))

		x = redrive(t, x)
		<-x.Done()
		require.Equal(t, errE, *x.Result().Error)

		before, calls := onlyRun(t, x), h.called()
		require.Equal(t, int32(1), before.Redrives)
		require.Equal(t, MapRunFailed, before.Status)

		x = redrive(t, x)
		require.Equal(t, `"W"`, succeeded(t, x))
		require.Equal(t, before, onlyRun(t, x))
		require.Equal(t, 1, countType(x, "MapRunRedriven"))
		require.Equal(t, calls+1, h.called())
	})
}

// A stop that finds the state waiting to try again after its ResultWriter failed
// leaves it the results: the redrive only writes.
func Test_redriveStoppedInARetryOfTheWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		puts := 0
		h := newWorkHost()
		h.s3 = func(string, any) (any, error) {
			puts++
			if puts == 1 {
				return nil, &pyError{kind: clientError, msg: "no such bucket"}
			}

			return NewObject(), nil
		}

		x := startRedrivable(t, distributedWork(typStandard, `"ResultWriter":{"Resource":"arn:aws:states:::s3:putObject",
			"Parameters":{"Bucket":"out","Prefix":"p"}},
			"Retry":[{"ErrorEquals":["States.Runtime"],"IntervalSeconds":60,"MaxAttempts":2}],`, twoTasks), fourInput, h)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		require.Equal(t, 1, puts)
		require.Equal(t, StatusRunning, x.Result().Status)
		require.True(t, x.Stop(nil, nil, time.Now()))

		calls := h.called()
		x = redrive(t, x)
		require.Contains(t, succeeded(t, x), onlyRun(t, x).ARN)
		require.Equal(t, 2, puts)
		require.Equal(t, calls, h.called(), "a child ran again")
		require.Equal(t, 2, countType(x, "MapRunSucceeded"))
		require.Equal(t, int32(1), onlyRun(t, x).Redrives)
	})
}

// Batches of other sizes that an ItemReader read, over three redrives: one that
// fails twice, and one that a stop finds running.
func Test_redriveUnequalBatches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		files := bucket(map[string]string{"f": fiveItems})
		h := newWorkHost()
		h.s3 = files.strict
		h.answer = (&answers{times: 2, id: "B", in: []string{`{"Items":[{"k":[2.0,null]},3]}`}}).answer

		x := startRedrivable(t, distributedWork(typStandard, readerFields+`"ItemBatcher":{"MaxItemsPerBatch":2},`,
			twoTasks), `{}`, h)
		<-x.Done()

		x = redrive(t, x)
		<-x.Done()
		require.Equal(t, MapRunCounts{Succeeded: 2, ResultsWritten: 2, Failed: 2, Total: 4}, onlyRun(t, x).Items)
		delete(files.bodies, "f")

		x = redrive(t, x)
		time.Sleep(2500 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, MapRunCounts{Succeeded: 4, ResultsWritten: 4, Running: 1, Total: 5}, onlyRun(t, x).Items)
		require.True(t, x.Stop(nil, nil, time.Now()))
		require.Equal(t, MapRunCounts{Succeeded: 4, ResultsWritten: 4, Aborted: 1, Total: 5}, onlyRun(t, x).Items)
		require.Equal(t, MapRunCounts{Succeeded: 2, ResultsWritten: 2, Aborted: 1, Total: 3}, onlyRun(t, x).Executions)

		x = redrive(t, x)
		require.JSONEq(t, `[{"Items":[0,null]},{"Items":[{"k":[2.0,null]},3]},{"Items":[4]}]`, succeeded(t, x))
		require.Equal(t, []string{getF}, files.calls)
		require.Equal(t, int32(3), onlyRun(t, x).Redrives)

		for params, n := range h.finished() {
			require.Equal(t, 1, n, params)
		}
	})
}

// A child that failed for good is no child that waits to run again, also when
// the map run is cut short before those have run.
func Test_redriveLostChildAmongWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		x := startRedrivable(t, distributedWork(typStandard, `"MaxConcurrency":1,"ToleratedFailureCount":1,`, `
			"A":{"Type":"Choice","Choices":[{"Variable":"$","NumericEquals":0,"Next":"L"}],"Default":"B"},
			"L":{"Type":"Pass","Next":"L"},
			"B":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"s":1,"in.$":"$"},
				"OutputPath":"$.in","End":true}`), `{"items":[0,1,2]}`, h)
		synctest.Wait()
		openAll(t, x)

		cut := MapRunCounts{Failed: 1, FailuresNotRedrivable: 1, Aborted: 2, Total: 3}

		for range 3 {
			require.True(t, x.Stop(nil, nil, time.Now()))
			require.Equal(t, cut, onlyRun(t, x).Items)
			require.Equal(t, cut, onlyRun(t, x).Executions)

			x = redrive(t, x)
			synctest.Wait()
			require.Equal(t, MapRunCounts{
				Failed: 1, FailuresNotRedrivable: 1, Running: 1, PendingRedrive: 1, Total: 3,
			}, onlyRun(t, x).Items)
		}

		require.Equal(t, `[null,1,2]`, succeeded(t, x))
	})
}

// faultyHost is a workHost whose timers panic while faulty is set.
type faultyHost struct {
	*workHost

	faulty atomic.Bool
}

func (h *faultyHost) After(d time.Duration, fn func()) func() {
	if h.faulty.Load() {
		panic("no timer")
	}

	return h.workHost.After(d, fn)
}

// A fault of the interpreter ends a redriven map run too, with its counts.
func Test_redriveEndedByAPanic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &faultyHost{workHost: newWorkHost()}
		x := startRedrivable(t, distributedWork(typStandard, `"MaxConcurrency":1,`,
			`"A":{"Type":"Wait","Seconds":1,"End":true}`), fourInput, h)
		synctest.Wait()
		openAll(t, x)
		require.True(t, x.Stop(nil, nil, time.Now()))

		h.faulty.Store(true)

		x = redrive(t, x)
		<-x.Done()
		require.Equal(t, statesRuntime, *x.Result().Error)

		r := onlyRun(t, x)
		require.Equal(t, MapRunFailed, r.Status)
		require.Equal(t, MapRunCounts{Aborted: 4, Total: 4}, r.Items)

		h.faulty.Store(false)
		require.Equal(t, `[0,1,2,3]`, succeeded(t, redrive(t, x)))
	})
}
