package asl

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// nestDistributed is a machine of Test_redriveAnywhere whose outer Map is a
// distributed one with children of type STANDARD. With batches, each child runs
// the items of its batch in an inline Map.
func nestDistributed(language, definition, fields string, batch int) string {
	const (
		config = `"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},`
		inner  = `"ItemProcessor":{"StartAt":"I",`
		end    = "}}}},\n\t\"Last\""
	)

	if batch == 0 {
		return strings.Replace(definition, inner, fields+`"ItemProcessor":{`+config+`"StartAt":"I",`, 1)
	}

	of := `"ItemsPath":"$.Items"`
	if language == JSONata {
		of = `"Items":"{% $states.input.Items %}"`
	}

	return strings.NewReplacer(
		inner, fields+`"ItemProcessor":{`+config+`"StartAt":"B","States":{"B":{"Type":"Map",`+of+`,"End":true,`+inner,
		end, "}}}"+end,
	).Replace(definition)
}

// childrenAnywhere is a case of Test_redriveAnywhereInChildren.
type childrenAnywhere struct {
	language, definition string
	// limit is the MaxConcurrency.
	limit int
	// batch is how many items a child has, 0 without an ItemBatcher.
	batch int
	// reads is whether an ItemReader reads the items.
	reads bool
	// failing makes one task call in eight fail, and the execution with it.
	failing bool
}

// A distributed Map whose execution stops or fails wherever chance has it, over
// and over, comes to what one that nothing interrupted comes to. It has one map
// run, whose counts add up whenever they are read. No child that has succeeded
// runs again, and nothing is read again once children have started.
func Test_redriveAnywhereInChildren(t *testing.T) {
	for _, tt := range []childrenAnywhere{
		{language: JSONPath, definition: pathNest},
		{language: JSONPath, definition: pathNest, limit: 3, failing: true},
		{language: JSONPath, definition: pathNest, limit: 20, reads: true, failing: true},
		{language: JSONPath, definition: pathNest, batch: 3, reads: true},
		{language: JSONPath, definition: pathNest, limit: 5, batch: 4, failing: true},
		{language: JSONata, definition: queryNest, limit: 7, failing: true},
		{language: JSONata, definition: queryNest, batch: 3},
	} {
		name := fmt.Sprintf("%s/limit=%d/batch=%d/reads=%v/failing=%v", tt.language, tt.limit, tt.batch, tt.reads, tt.failing)
		t.Run(name, func(t *testing.T) {
			fields, retry := ``, nestRetry

			if tt.batch > 0 {
				fields = `"ItemBatcher":{"MaxItemsPerBatch":` + strconv.Itoa(tt.batch) + `},`
			}

			if tt.reads {
				fields += `"ItemReader":{"Resource":"arn:aws:states:::s3:getObject","ReaderConfig":{"InputType":"JSON"},
					"Parameters":{"Bucket":"b","Key":"f"}},`
			}

			if tt.failing {
				retry = `"Comment":""`
			}

			tt.definition = nestDistributed(tt.language, tt.definition, fields, tt.batch)
			tt.definition = strings.NewReplacer("LIMIT", strconv.Itoa(tt.limit), "RETRY", retry).Replace(tt.definition)
			tt.test(t)
		})
	}
}

// childWatch follows the children of an execution over its redrives.
type childWatch struct {
	*workHost
	*cutter

	batch int

	mu sync.Mutex
	// calls are how many tasks each item called.
	calls map[int64]int
	reads int

	// succeeded are the children that have, with the calls of their items then,
	// and total and readsThen what there was at the end of the run before.
	succeeded map[int]int
	total     int64
	readsThen int
}

func (w *childWatch) s3(string, any) (any, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.reads++
	input := nestInput()

	return strings.TrimSuffix(strings.TrimPrefix(input, `{"items":`), "}"), nil
}

// called counts a call and stops the run it is of now and then, while a turn of
// it may open other children.
func (w *childWatch) called(params *Object) {
	id, _ := params.Value("id").(int64)

	w.mu.Lock()
	w.calls[id]++
	w.mu.Unlock()

	w.cutter.mu.Lock()
	defer w.cutter.mu.Unlock()

	if w.cuts < maxCuts && w.intN(40) == 0 {
		w.cuts++

		go w.run.Stop(nil, nil, time.Now())
	}
}

// callsOf are the calls of the items of the child i.
func (w *childWatch) callsOf(i int) int {
	w.mu.Lock()
	defer w.mu.Unlock()

	size := max(w.batch, 1)
	n := 0

	for id := i * size; id < (i+1)*size; id++ {
		n += w.calls[int64(id)]
	}

	return n
}

// ended checks the map run of x, a run that has ended.
func (w *childWatch) ended(t *testing.T, x *Execution) {
	t.Helper()

	runs := x.MapRuns()
	if len(runs) == 0 {
		return
	}

	r := onlyRun(t, x)

	w.mu.Lock()
	if w.total > 0 {
		require.Equal(t, w.readsThen, w.reads, "the items were read again")
	}

	w.total, w.readsThen = r.Items.Total, w.reads
	w.mu.Unlock()

	for i, n := range w.succeeded {
		require.Equal(t, n, w.callsOf(i), "the child %d ran again", i)
	}

	if x.redrive == nil || x.redrive.left == nil {
		return
	}

	c := x.redrive.left.progress.ofChildren()
	if c == nil {
		return
	}

	count := 0

	for i, s := range c.states {
		if s == partSucceeded {
			w.succeeded[i] = w.callsOf(i)
			count++
		}
	}

	require.Len(t, w.succeeded, count, "a child that had succeeded has not any more")
	require.Equal(t, int64(count), r.Executions.Succeeded)
}

func (tt childrenAnywhere) test(t *testing.T) {
	t.Helper()

	var (
		want   Result
		events map[string]int
	)

	synctest.Test(t, func(t *testing.T) {
		w := &childWatch{}
		h := newWorkHost()
		h.s3 = w.s3
		x := startRedrivable(t, tt.definition, nestInput(), h)
		succeeded(t, x)
		require.Equal(t, int64(nestItems), onlyRun(t, x).Items.Succeeded)

		want, events = x.Result(), countOnce(x)
	})

	synctest.Test(t, func(t *testing.T) {
		c := &cutter{dice: newDice(t)}
		w := &childWatch{
			workHost: newWorkHost(), cutter: c, batch: tt.batch, calls: map[int64]int{}, succeeded: map[int]int{},
		}
		w.workHost.s3 = w.s3
		w.answer = func(n int, params *Object) (any, *Failure) {
			w.called(params)

			if tt.failing && c.intN(8) == 0 {
				return failCall(n)(n, params)
			}

			return nil, nil
		}

		cfg := redrivable(t, tt.definition, nestInput(), w)
		cfg.OnEvents = c.betweenTurns
		x := c.next(func() *Execution { return Start(cfg) })

		for {
			switch c.intN(6) {
			case 0:
				x.Stop(nil, nil, time.Now())
			case 1:
				time.Sleep(time.Duration(c.intN(400))*time.Millisecond + time.Millisecond/2)
				synctest.Wait()

				for _, r := range x.MapRuns() {
					sums(t, r)
				}

				x.Stop(nil, nil, time.Now())
			default:
			}

			<-x.Done()
			synctest.Wait()
			w.ended(t, x)

			if x.Result().Status == StatusSucceeded {
				break
			}

			x = c.next(func() *Execution { return redrive(t, x) })
		}

		require.Equal(t, Compact(want.Output), Compact(x.Result().Output))
		require.Equal(t, events, countOnce(x))
		require.Equal(t, int64(nestItems), onlyRun(t, x).Items.Succeeded)

		t.Logf("%d redrives, %d of the map run, %d stops between turns", x.Result().Redrives, onlyRun(t, x).Redrives, c.cuts)
	})
}
