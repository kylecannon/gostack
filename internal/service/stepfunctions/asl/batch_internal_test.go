package asl

import (
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// batchedItems is more items than batching takes in three turns.
const batchedItems = 4 * stepBudget

// batching is the fields of a distributed Map state in language that puts
// batchedItems items into batches of one.
func batching(language string) string {
	fields := `"Items":"{% [1..` + itoa(batchedItems) + `] %}","ItemSelector":"{% $states.context.Map.Item.Value %}"`
	if language == JSONPath {
		fields = `"ItemsPath":"$.items","ItemSelector":{"v.$":"$$.Map.Item.Value"}`
	}

	return `"Type":"Map","QueryLanguage":"` + language + `",` + fields + `,"ItemBatcher":{"MaxItemsPerBatch":1},` +
		distributed
}

func batchingInput() string {
	items := make([]any, batchedItems)
	for i := range items {
		items[i] = int64(i)
	}

	return Compact(obj("items", items))
}

// runAnd runs definition in one turn and calls next in it once the first
// states have run, between two pieces of the work they left queued.
func runAnd(t *testing.T, definition string, next func(x *Execution)) *Execution {
	t.Helper()

	prog, err := ParseProgram(definition)
	require.NoError(t, err)

	x := newExecution(Config{
		Program: prog, Host: fakeHost{}, Input: mustJSON(t, batchingInput()), Start: time.Now(),
		MachineARN: testMachine,
	})

	x.turn(func() {
		x.begin()
		x.schedule(func() { next(x) })
	})

	return x
}

// An execution that halts while a Map state batches its items ends without
// opening a batch.
func Test_itemBatcher_halted(t *testing.T) {
	tests := []struct {
		name       string
		halt       func(x *Execution)
		wantStatus string
		wantRun    string
	}{
		{
			"a stop",
			func(x *Execution) { x.applyStop(&stopRequest{err: new("E"), cause: new("c"), at: time.Now()}) },
			StatusAborted, MapRunAborted,
		},
		{
			"a machine timeout",
			func(x *Execution) {
				x.halt = haltTimedOut
				x.wakeAll()
			},
			StatusTimedOut, MapRunFailed,
		},
	}

	for _, language := range []string{JSONPath, JSONata} {
		for _, tt := range tests {
			t.Run(language+" "+tt.name, func(t *testing.T) {
				x := runAnd(t, `{"StartAt":"S","States":{"S":{`+batching(language)+`,"End":true}}}`, tt.halt)

				select {
				case <-x.Done():
				default:
					require.Fail(t, "the execution did not end")
				}

				require.Equal(t, tt.wantStatus, x.Result().Status)
				require.Zero(t, x.opened, "batches were opened")
				require.Len(t, x.MapRuns(), 1)
				require.Equal(t, tt.wantRun, x.MapRuns()[0].Status)
				require.Zero(t, x.MapRuns()[0].Items.Total)
			})
		}
	}
}

// A sibling branch that fails while a Map state batches its items cancels it:
// the state the failure is caught in runs on, no batch is opened, and the
// ItemSelector, which in the JSONata machine fails on the last item, is not
// evaluated any more.
func Test_itemBatcher_siblingFails(t *testing.T) {
	for _, language := range []string{JSONPath, JSONata} {
		t.Run(language, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				state := strings.Replace(batching(language), `$states.context.Map.Item.Value`,
					`$states.context.Map.Item.Value = `+itoa(batchedItems)+` ? $nope : 1`, 1)

				x := run(t, `{"StartAt":"P","States":{"P":{"Type":"Parallel","End":true,"Branches":[
					{"StartAt":"S","States":{"S":{`+state+`,"End":true}}},
					{"StartAt":"F","States":{"F":{"Type":"Fail","Error":"E"}}}],
					"Catch":[{"ErrorEquals":["E"],"Next":"W"}]},
					"W":{"Type":"Wait","Seconds":1,"End":true}}}`, batchingInput(), nil)
				<-x.Done()

				require.Equal(t, StatusSucceeded, x.Result().Status, deref(x.Result().Cause))
				require.NotContains(t, eventTypes(x), evEvaluationFailed)
				require.Zero(t, x.opened, "batches were opened")
				require.Equal(t, MapRunAborted, x.MapRuns()[0].Status)
			})
		})
	}
}

// Batching over several turns makes the batches it makes in one.
func Test_itemBatcher_manyItems(t *testing.T) {
	x := run(t, distributedQuery(`"Items":"{% [1..200] %}","ItemBatcher":{"MaxItemsPerBatch":90},
		"Output":"{% $states.result.($count(Items) & '-' & Items[0]) %}"`), `{}`, nil)
	<-x.Done()

	require.Equal(t, `["90-1","90-91","20-181"]`, Compact(x.Result().Output))
}

// yieldHost is a fakeHost whose timers fire on another goroutine once that has
// let others run yields times, whatever the time.
type yieldHost struct {
	fakeHost

	yields int
}

func (h yieldHost) After(_ time.Duration, fn func()) func() {
	go func() {
		yield(h.yields)
		fn()
	}()

	return func() {}
}

func yield(times int) {
	for range times {
		runtime.Gosched()
	}
}

// A stop or a machine timeout from another goroutine at any point of the
// batching ends the execution, and leaves no goroutine: the bubble would not
// end with one.
func Test_itemBatcher_haltedAnywhere(t *testing.T) {
	const (
		rounds = 16
		apart  = 50
	)

	definition := `{"TimeoutSeconds":60,"StartAt":"S","States":{"S":{` + batching(JSONata) + `,"End":true}}}`

	requireEnded := func(t *testing.T, x *Execution, statuses ...string) {
		t.Helper()

		<-x.Done()
		assert.Contains(t, statuses, x.Result().Status)

		for _, r := range x.MapRuns() {
			assert.NotEqual(t, MapRunRunning, r.Status)
			assert.Zero(t, r.Items.Running)
		}
	}

	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup

		for i := range rounds {
			wg.Go(func() {
				x := run(t, definition, `{}`, nil)
				yield(i * apart)

				if x.Stop(nil, nil, time.Now()) {
					requireEnded(t, x, StatusAborted)
				} else {
					requireEnded(t, x, StatusSucceeded)
				}
			})
			wg.Go(func() {
				x := startOn(t, definition, `{}`, yieldHost{yields: i * apart})
				requireEnded(t, x, StatusTimedOut, StatusSucceeded)
			})
		}

		wg.Wait()
	})
}
