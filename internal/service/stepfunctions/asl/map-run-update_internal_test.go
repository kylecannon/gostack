package asl

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// callItem is an item that calls the test integration with its input.
const callItem = `"P":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"v.$":"$"},` +
	`"OutputPath":"$.v","End":true}`

// queryCallItem is callItem as a JSONata state.
const queryCallItem = `"P":{"Type":"Task","Resource":"arn:aws:states:::test:call",` +
	`"Arguments":{"v":"{% $states.input %}"},"Output":"{% $states.result.v %}","End":true}`

// updateMachines are a distributed Map state over the array items of its
// input, with the fields given, whose items call the test integration: in
// JSONPath, and in JSONata, where an expression gives up the execution's lock
// and keeps the turn's.
func updateMachines(fields string) map[string]string {
	const processor = `"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},` +
		`"StartAt":"P","States":{`

	return map[string]string{
		JSONPath: `{"StartAt":"M","States":{"M":{"Type":"Map",` + fields + `"ItemsPath":"$.items",` + processor +
			callItem + `}},"End":true}}}`,
		JSONata: `{"QueryLanguage":"JSONata","StartAt":"M","States":{"M":{"Type":"Map",` + fields +
			`"Items":"{% $states.input.items %}","ItemSelector":"{% $states.context.Map.Item.Value %}",` + processor +
			queryCallItem + `}},"End":true}}}`,
	}
}

// gateHost answers a call once release is closed, unless the call is cancelled
// first.
type gateHost struct {
	fakeHost

	release chan struct{}
}

func (h gateHost) Call(ctx context.Context, call *ServiceCall) (any, error) {
	select {
	case <-h.release:
		return call.Parameters, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("call: %w", ctx.Err())
	}
}

// An update that comes while an ItemBatcher still makes the batches is obeyed
// by the run once it hands them out, and opens nothing before.
func Test_UpdateMapRun_whileBatching(t *testing.T) {
	const fields = `"MaxConcurrency":1,"ToleratedFailureCount":1,"ItemBatcher":{"MaxItemsPerBatch":1},`

	for language, definition := range updateMachines(fields) {
		t.Run(language, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				prog, err := ParseProgram(definition)
				require.NoError(t, err)

				x := newExecution(Config{
					Program: prog, Host: gateHost{release: make(chan struct{})}, Input: mustJSON(t, batchingInput()),
					Start: time.Now(), MachineARN: testMachine,
				})

				x.turn(func() {
					x.begin()
					x.schedule(func() {
						require.True(t, x.changeMapRun(x.mapRuns[0].ARN, MapRunUpdate{
							MaxConcurrency: new(int64(3)), ToleratedFailureCount: new(int64(7)),
						}))
						require.Zero(t, x.opened, "an item was opened before the batches were made")
					})
				})
				synctest.Wait()

				r := x.MapRuns()[0]
				require.Equal(t, int64(3), r.MaxConcurrency)
				require.Equal(t, int64(7), r.ToleratedFailureCount)
				require.Equal(t, MapRunCounts{Running: 3, Total: 3}, r.Items)

				require.True(t, x.Stop(nil, nil, time.Now()))
				<-x.Done()
			})
		})
	}
}

// heldHost is a fakeHost whose clock, from the hold-th reading after armed is
// set, waits for release: whoever runs the execution waits with it.
type heldHost struct {
	gateHost

	armed    *atomic.Bool
	readings *atomic.Int64
	hold     int64
	free     chan struct{}
}

func (h heldHost) Now() time.Time {
	if h.armed.Load() && h.readings.Add(1) >= h.hold {
		<-h.free
	}

	return time.Now()
}

// UpdateMapRun returns once the change is made, however much the execution has
// queued: the clock of the run stands still, once the update has had its turn,
// until UpdateMapRun has returned. A caller that ran the queue would wait for
// itself, which the bubble reports as a deadlock.
func Test_UpdateMapRun_leavesTheQueue(t *testing.T) {
	const items = 20 * stepBudget

	synctest.Test(t, func(t *testing.T) {
		// The first item holds the only worker, and every other passes on.
		const processor = `"P":{"Type":"Choice","Choices":[{"Variable":"$","NumericEquals":0,"Next":"T"}],"Default":"S"},
			"T":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true},"S":{"Type":"Pass","End":true}`

		h := heldHost{
			release: make(chan struct{}), armed: &atomic.Bool{}, readings: &atomic.Int64{},
			// More states than one turn runs before it lets others in.
			hold: 4 * stepBudget, free: make(chan struct{}),
		}

		input := make([]any, items)
		for i := range input {
			input[i] = int64(i)
		}

		x := startOn(t, distributedMap(`"MaxConcurrency":1,`, processor), Compact(input), h)
		synctest.Wait()

		arn := x.MapRuns()[0].ARN

		h.armed.Store(true)
		require.True(t, x.UpdateMapRun(arn, MapRunUpdate{MaxConcurrency: new(int64(2))}))
		close(h.free)
		synctest.Wait()

		require.Equal(t, MapRunCounts{Running: 1, Succeeded: items - 1, ResultsWritten: items - 1, Total: items},
			x.MapRuns()[0].Items)

		close(h.release)
		<-x.Done()
		require.Equal(t, StatusSucceeded, x.Result().Status)
	})
}

// An update waits for the turn before it, though an expression gives up the
// execution's lock and DescribeMapRun reads the run meanwhile. Applied without
// the turn's lock it could finish the run in the middle of an item's opening.
func Test_UpdateMapRun_waitsForTheTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := gateHost{release: make(chan struct{})}
		x := startOn(t, updateMachines(`"MaxConcurrency":1,`)[JSONata], `{"items":[1,2,3]}`, h)
		synctest.Wait()

		updated := make(chan struct{})

		x.turn(func() {
			// As evaluate does for as long as an expression runs.
			x.mu.Unlock()
			defer x.mu.Lock()

			go func() {
				defer close(updated)

				assert.True(t, x.UpdateMapRun(x.MapRuns()[0].ARN, MapRunUpdate{MaxConcurrency: new(int64(2))}))
			}()

			yield(10_000)

			r := x.MapRuns()[0]
			assert.Equal(t, int64(1), r.MaxConcurrency, "changed in another turn")
			assert.Equal(t, MapRunCounts{Running: 1, Total: 1}, r.Items)
		})

		<-updated
		require.Equal(t, int64(2), x.MapRuns()[0].MaxConcurrency)

		close(h.release)
		<-x.Done()
		require.Equal(t, `[1,2,3]`, Compact(x.Result().Output))
	})
}

// An update is refused, and opens nothing, once the execution has halted, also
// before its Map state has ended. A turn that has run its budget of states lets
// others in while it holds the work it goes on with, so a stop can come before
// that work, and an update between the two.
func Test_UpdateMapRun_halted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := gateHost{release: make(chan struct{})}
		x := startOn(t, updateMachines(`"MaxConcurrency":1,`)[JSONPath], `{"items":[1,2,3]}`, h)
		synctest.Wait()

		before := x.MapRuns()[0]

		x.turn(func() {
			x.halt = haltStopped
			assert.False(t, x.changeMapRun(before.ARN, MapRunUpdate{MaxConcurrency: new(int64(3))}))
			x.halt = haltNone
		})
		require.Equal(t, before, x.MapRuns()[0])

		require.True(t, x.Stop(nil, nil, time.Now()))
		<-x.Done()
	})
}

// A run that has ended is refused and stays as it was, though its execution
// goes on: one that succeeded, one whose failure was caught, and one that a
// failed sibling branch cancelled.
func Test_UpdateMapRun_executionGoesOn(t *testing.T) {
	const (
		wait    = `"W":{"Type":"Wait","Seconds":3600,"End":true}`
		mapHead = `"M":{"Type":"Map","ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED",
			"ExecutionType":"STANDARD"},"StartAt":"P","States":{`
		caught = `"Catch":[{"ErrorEquals":["States.ALL"],"Next":"W"}]`
	)

	tests := []struct {
		name string
		give string
		want string
	}{
		{
			"succeeded", `{"StartAt":"M","States":{` + mapHead + passItem + `}},"Next":"W"},` + wait + `}}`,
			MapRunSucceeded,
		},
		{
			"failed", `{"StartAt":"M","States":{` + mapHead + `"P":{"Type":"Fail"}}},` + caught + `,"Next":"W"},` +
				wait + `}}`, MapRunFailed,
		},
		{
			"cancelled", `{"StartAt":"Par","States":{"Par":{"Type":"Parallel","Next":"W",` + caught + `,"Branches":[
				{"StartAt":"M","States":{` + mapHead + `"P":{"Type":"Wait","Seconds":9,"End":true}}},"End":true}}},
				{"StartAt":"F","States":{"F":{"Type":"Fail"}}}]},` + wait + `}}`, MapRunAborted,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := run(t, tt.give, oneTwo, nil)
				synctest.Wait()

				require.Equal(t, StatusRunning, x.Result().Status)

				before := x.MapRuns()[0]
				require.Equal(t, tt.want, before.Status)
				require.False(t, x.UpdateMapRun(before.ARN, MapRunUpdate{
					MaxConcurrency: new(int64(9)), ToleratedFailureCount: new(int64(9)),
				}))
				require.Equal(t, before, x.MapRuns()[0])
				require.Empty(t, x.going, "an ended run is kept")

				require.True(t, x.Stop(nil, nil, time.Now()))
				<-x.Done()
			})
		})
	}
}

// updates are changes several callers make in a loop, among them no limit, one
// and more than there are items.
var updates = []MapRunUpdate{
	{MaxConcurrency: new(int64(1))},
	{MaxConcurrency: new(int64(0))},
	{MaxConcurrency: new(int64(3)), ToleratedFailureCount: new(int64(1000))},
	{},
	{MaxConcurrency: new(int64(1000))},
	{ToleratedFailurePercentage: new(100.0)},
	{MaxConcurrency: new(int64(2))},
}

// updateUntilEnded makes the updates from the from-th on to the map run of x,
// each after change, which gets how many came before it, until one is refused or
// x ends without a map run.
func updateUntilEnded(x *Execution, from int, change func(n int, u *MapRunUpdate)) {
	for n := 0; ; {
		runs := x.MapRuns()
		if len(runs) == 0 {
			if x.Result().Status != StatusRunning {
				return
			}

			yield(1)

			continue
		}

		u := updates[(from+n)%len(updates)]
		change(n, &u)

		if !x.UpdateMapRun(runs[0].ARN, u) {
			return
		}

		n++
	}
}

// stopAndCheck stops x and checks that it ended once and left its map runs
// settled and refusing an update.
func stopAndCheck(t *testing.T, x *Execution) {
	t.Helper()

	stopped := x.Stop(nil, nil, time.Now())
	<-x.Done()

	if status := x.Result().Status; stopped {
		assert.Equal(t, StatusAborted, status)
	} else {
		assert.Contains(t, []string{StatusSucceeded, StatusFailed}, status)
	}

	for _, r := range x.MapRuns() {
		settled(t, &r)
		assert.False(t, x.UpdateMapRun(r.ARN, MapRunUpdate{}))
	}
}

// settled is every item of r counted once and none running.
func settled(t *testing.T, r *MapRun) {
	t.Helper()

	for _, n := range []MapRunCounts{r.Items, r.Executions} {
		assert.Zero(t, n.Running)
		assert.Equal(t, n.Total, n.Aborted+n.Failed+n.Succeeded)
	}

	assert.NotEqual(t, MapRunRunning, r.Status)
	assert.False(t, r.Stop.IsZero())
}

// Updates from several goroutines while items end, and until the run has ended,
// neither lose an item nor run one twice, and each is taken or refused: the
// run succeeds with the result of every item in its place. Run it under -race
// with -count.
func Test_UpdateMapRun_whileItemsEnd(t *testing.T) {
	const (
		items   = 60
		callers = 4
	)

	for language, definition := range updateMachines(`"MaxConcurrency":2,`) {
		t.Run(language, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int64

				want := make([]any, items)
				for i := range want {
					want[i] = int64(i)
				}

				x := run(t, definition, Compact(obj("items", want)), func(call *TaskCall) (any, *Failure) {
					yield(int(calls.Add(1)) % 7)

					return call.Parameters, nil
				})

				var wg sync.WaitGroup

				for caller := range callers {
					wg.Go(func() { updateUntilEnded(x, caller, func(int, *MapRunUpdate) {}) })
				}

				wg.Wait()
				<-x.Done()

				r := x.Result()
				assert.Equal(t, StatusSucceeded, r.Status, deref(r.Cause))
				assert.Equal(t, Compact(want), Compact(r.Output))
				assert.Equal(t, int64(items), calls.Load(), "calls")

				ended := x.MapRuns()[0]
				settled(t, &ended)
				assert.Equal(t, int64(items), ended.Items.Succeeded)
				assert.False(t, x.UpdateMapRun(ended.ARN, MapRunUpdate{MaxConcurrency: new(int64(9))}))
				assert.Equal(t, ended, x.MapRuns()[0], "an ended run changed")
			})
		})
	}
}

// A stop at any point of the updates of a run ends it once: as aborted, or as
// failed when an update lowered the tolerance under the failures it had first.
// It leaves no goroutine: the bubble would not end with one. Run it under -race
// with -count.
func Test_UpdateMapRun_againstStop(t *testing.T) {
	const (
		rounds = 12
		apart  = 40
	)

	input := `{"items":` + Compact(mustJSON(t, `[0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15,16,17,18,19]`)) + `}`

	for language, definition := range updateMachines(`"MaxConcurrency":2,"ToleratedFailureCount":100,`) {
		t.Run(language, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var wg sync.WaitGroup

				for i := range rounds {
					var calls atomic.Int64

					// Every fourth call fails.
					x := run(t, definition, input, func(call *TaskCall) (any, *Failure) {
						n := int(calls.Add(1))
						yield(n % 5)

						if n%4 == 0 {
							return nil, &Failure{Event: evTaskFailed, Name: new("E"), Cause: new("")}
						}

						return call.Parameters, nil
					})

					wg.Go(func() {
						updateUntilEnded(x, i, func(n int, u *MapRunUpdate) {
							if n > 5 && i%3 == 0 {
								u.ToleratedFailureCount = new(int64(0))
							}
						})
					})

					wg.Go(func() {
						yield(i * apart)
						stopAndCheck(t, x)
					})
				}

				wg.Wait()
			})
		})
	}
}
