package asl

import (
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// The types of the child executions of a distributed Map.
const (
	typStandard = "STANDARD"
	typExpress  = "EXPRESS"
)

// distributedWork is a machine whose distributed Map state D has the given
// fields and whose children, of the type given, run the states of a program that
// starts at A.
func distributedWork(typ, fields, states string) string {
	return `{"StartAt":"D","States":{` + distributedState(typ, fields, states) + `}}`
}

func distributedState(typ, fields, states string) string {
	return `"D":{"Type":"Map","ItemsPath":"$.items",` + fields + `"End":true,"ItemProcessor":{"ProcessorConfig":{
		"Mode":"DISTRIBUTED","ExecutionType":"` + typ + `"},"StartAt":"A","States":{` + states + `}}}`
}

// twoTasks are the states of a child that calls a task A and then a task B, of a
// second each, and comes to its item, which only a variable has by then.
const twoTasks = `"A":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"id":"A","s":1,"in.$":"$"},
		"Assign":{"seen.$":"$.in"},"OutputPath":"$.id","Next":"B"},
	"B":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"id":"B","s":1,"in.$":"$seen"},
		"OutputPath":"$.in","End":true}`

const (
	fiveItems = `[0,null,{"k":[2.0,null]},3,4]`
	fiveInput = `{"items":` + fiveItems + `}`
)

// answers makes the first calls for id with an input of in fail, as many of them
// as times says, a moment after the calls that end when they do. With late set
// they take that much longer, and with slow too they do not fail.
type answers struct {
	mu    sync.Mutex
	times int
	id    string
	in    []string
	late  time.Duration
	slow  bool
}

func (a *answers) answer(_ int, params *Object) (any, *Failure) {
	if params.Value("id") != a.id || !slices.Contains(a.in, Compact(params.Value("in"))) {
		return nil, nil
	}

	a.mu.Lock()
	a.times--
	over := a.times < 0
	a.mu.Unlock()

	if over {
		return nil, nil
	}

	time.Sleep(a.late + 100*time.Millisecond)

	if a.slow {
		return nil, nil
	}

	return nil, &Failure{Event: evTaskFailed, Name: new(errE)}
}

// sums checks that the counts of r add up: every item that was ever opened is in
// one of them.
func sums(t *testing.T, r MapRun) {
	t.Helper()

	for _, c := range []MapRunCounts{r.Items, r.Executions} {
		require.Equal(t, c.Total, c.Pending+c.Running+c.Succeeded+c.Failed+c.Aborted+c.TimedOut+c.PendingRedrive, "%+v", c)
		require.Equal(t, c.Succeeded, c.ResultsWritten, "%+v", c)
		require.LessOrEqual(t, c.FailuresNotRedrivable, c.Failed, "%+v", c)

		if r.Status != MapRunRunning {
			require.Zero(t, c.Running+c.PendingRedrive, "%+v", c)
			require.False(t, r.Stop.IsZero())
		}
	}
}

// onlyRun is the one map run of x, with counts that add up.
func onlyRun(t *testing.T, x *Execution) MapRun {
	t.Helper()

	runs := x.MapRuns()
	require.Len(t, runs, 1)
	sums(t, runs[0])

	return runs[0]
}

// succeeded waits for x to succeed and returns its output.
func succeeded(t *testing.T, x *Execution) string {
	t.Helper()

	<-x.Done()

	r := x.Result()
	require.Equal(t, StatusSucceeded, r.Status, "%v %v", deref(r.Error), deref(r.Cause))

	return Compact(r.Output)
}

// mapRunCut is a case of Test_redriveMapRun: how the first run ends, with the
// item 3 in its second task.
type mapRunCut struct {
	// slow is whether the task takes until after the end, and stops whether that
	// is a stop.
	slow, stops bool
	typ         string
	// limit is the MaxConcurrency.
	limit  int
	status string
	counts MapRunCounts
}

// A redrive goes on with the map run: the children that did not succeed run
// again, one of type STANDARD from the state it was at and one of type EXPRESS
// from the start, and those that had not started start.
func Test_redriveMapRun(t *testing.T) {
	for name, tt := range map[string]mapRunCut{
		"a failure": {status: MapRunFailed, counts: MapRunCounts{Failed: 1}},
		"stopped":   {slow: true, stops: true, status: MapRunAborted, counts: MapRunCounts{Aborted: 1}},
		"timed out": {slow: true, status: MapRunFailed, counts: MapRunCounts{Aborted: 1}},
	} {
		for _, tt.typ = range []string{typStandard, typExpress} {
			for _, tt.limit = range []int{0, 1, 2} {
				t.Run(fmt.Sprint(name, " ", tt.typ, " ", tt.limit), func(t *testing.T) { synctest.Test(t, tt.test) })
			}
		}
	}
}

func (tt mapRunCut) test(t *testing.T) {
	x, h := tt.firstRun(t)
	<-x.Done()

	want := tt.counts
	want.Succeeded, want.ResultsWritten, want.Total = 4, 4, 5
	again := 1

	if tt.typ == typExpress {
		again++
	}

	// One at a time, the last item had not started.
	if tt.limit == 1 {
		want.Succeeded, want.ResultsWritten, want.Total = 3, 3, 4
		again += 2
	}

	before := onlyRun(t, x)
	require.Equal(t, tt.status, before.Status)
	require.Equal(t, want, before.Items)
	require.Equal(t, want, before.Executions)

	calls, last := h.called(), x.Result().Events

	time.Sleep(time.Hour)

	at := time.Now()
	n := redrive(t, x)

	time.Sleep(time.Second / 2)
	synctest.Wait()

	r := onlyRun(t, n)
	require.Equal(t, MapRunRunning, r.Status)
	require.True(t, r.Stop.IsZero())
	require.Equal(t, int32(1), r.Redrives)
	require.Equal(t, at, r.RedriveDate)
	require.Equal(t, MapRunCounts{
		Succeeded: want.Succeeded, ResultsWritten: want.Succeeded, Running: 1, Total: want.Total,
	}, r.Items)

	if tt.limit == 0 {
		n.mu.Lock()
		require.Equal(t, 1, n.going[r.ARN].workers, "one child runs")
		n.mu.Unlock()
	}

	require.Equal(t, fiveItems, succeeded(t, n))
	require.Equal(t, calls+again, h.called())

	r = onlyRun(t, n)
	require.Equal(t, MapRunCounts{Succeeded: 5, ResultsWritten: 5, Total: 5}, r.Items)
	require.Equal(t, MapRunCounts{Succeeded: 5, ResultsWritten: 5, Total: 5}, r.Executions)
	require.Equal(t, MapRunSucceeded, r.Status)
	require.Equal(t, before.ARN, r.ARN)
	require.Equal(t, before.Start, r.Start)
	require.Equal(t, before, onlyRun(t, x), "the run before keeps its map run as it was")

	require.Equal(t, fmt.Sprintln(last+1, last, "ExecutionRedriven")+
		fmt.Sprintln(last+2, last+1, "MapRunRedriven")+
		fmt.Sprintln(last+3, last+2, "MapRunSucceeded")+
		fmt.Sprintln(last+4, last+3, "MapStateSucceeded")+
		fmt.Sprintln(last+5, last+3, "MapStateExited")+
		fmt.Sprintln(last+6, last+5, "ExecutionSucceeded"), chainFrom(n, last+1))

	d := n.History()[last+1].MapRunRedrivenEventDetails
	require.Equal(t, r.ARN, *d.MapRunArn)
	require.Equal(t, int32(1), *d.RedriveCount)
}

// firstRun starts the run of tt that ends with the item 3 unfinished.
func (tt mapRunCut) firstRun(t *testing.T) (*Execution, *workHost) {
	t.Helper()

	const timeout = 20

	a := &answers{times: 1, id: "B", in: []string{"3"}, late: timeout / 2 * time.Second, slow: tt.slow}
	if tt.slow {
		a.late *= 4
	}

	h := newWorkHost()
	h.answer = a.answer

	definition := distributedWork(tt.typ, `"MaxConcurrency":`+strconv.Itoa(tt.limit)+`,`, twoTasks)
	if !tt.stops {
		definition = `{"TimeoutSeconds":` + strconv.Itoa(timeout) + `,` + definition[1:]
	}

	x := startRedrivable(t, definition, fiveInput, h)

	if tt.stops {
		time.Sleep(timeout * time.Second)
		require.True(t, x.Stop(nil, nil, time.Now()))
	}

	return x, h
}

// insideStates are the states of a child that holds a Parallel state with an
// inline Map, a chain of tasks and a branch of null, with variables of the child,
// of the branches and of the items.
const insideStates = `"A":{"Type":"Pass","Assign":{"item.$":"$","n":1.0},"Next":"A2"},
	"A2":{"Type":"Pass","Assign":{"n.$":"States.MathAdd(2, 3)"},"Next":"P"},
	"P":{"Type":"Parallel","Assign":{"got.$":"$[1]"},"Next":"Z","Branches":[
		{"StartAt":"M","States":{"M":{"Type":"Map","ItemsPath":"$.sub","MaxConcurrency":1,"End":true,
			"ItemProcessor":{"StartAt":"I1","States":{
			"I1":{"Type":"Pass","Assign":{"s.$":"$"},"Next":"I2"},
			"I2":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"id":"I2","s":1,"s1.$":"$s",
				"item.$":"$item.id","n.$":"$n"},"End":true}}}}}},
		{"StartAt":"T1","States":{
			"T1":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"id":"T1","s":1.25,"item.$":"$.id"},
				"Assign":{"t.$":"$.item"},"Next":"T2"},
			"T2":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"id":"T2","s":1.25,"t.$":"$t"},
				"End":true}}},
		{"StartAt":"N","States":{"N":{"Type":"Pass","InputPath":"$.none","End":true}}}]},
	"Z":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"id":"Z","s":1,"got.$":"$got","n.$":"$n",
		"item.$":"$item","all.$":"$"},"End":true}`

const insideInput = `{"items":[{"id":0,"none":null,"sub":[1,"b"]},
	{"id":1,"none":null,"sub":[{"c":[null,2.0]},9007199254740993]}]}`

// A child of type STANDARD goes on inside a Parallel state and an inline Map
// with what they had done and the variables they had set, wherever it stopped.
func Test_redriveInsideChildren(t *testing.T) {
	definition := distributedWork(typStandard, ``, insideStates)

	var (
		want  string
		calls int
	)

	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		want, calls = succeeded(t, startRedrivable(t, definition, insideInput, h)), h.called()
	})

	for _, stops := range [][]time.Duration{
		{500 * time.Millisecond},
		{1100 * time.Millisecond},
		{1300 * time.Millisecond},
		{2100 * time.Millisecond},
		{2600 * time.Millisecond},
		{1100 * time.Millisecond, 1100 * time.Millisecond, 500 * time.Millisecond},
		{1300 * time.Millisecond, 800 * time.Millisecond, 200 * time.Millisecond, 1300 * time.Millisecond},
	} {
		t.Run(fmt.Sprint(stops), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newWorkHost()
				x := startRedrivable(t, definition, insideInput, h)

				for _, after := range stops {
					time.Sleep(after)
					synctest.Wait()
					require.True(t, x.Stop(nil, nil, time.Now()))
					onlyRun(t, x)

					x = redrive(t, x)
				}

				require.Equal(t, want, succeeded(t, x))
				require.Len(t, h.finished(), calls, "every task came to its end")

				for params, n := range h.finished() {
					require.Equal(t, 1, n, params)
				}

				require.Equal(t, int32(len(stops)), onlyRun(t, x).Redrives)
			})
		})
	}
}

// What a state of a child assigned that failed after it is not a variable when
// the state runs again, and a variable set before it is.
func Test_redriveVariablesOfAChild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		h.answer = func(n int, _ *Object) (any, *Failure) {
			if n == 1 {
				// The state assigns v, and fails on its OutputPath.
				return obj("v", int64(2)), nil
			}

			return nil, nil
		}

		x := startRedrivable(t, distributedWork(typStandard, ``, `
			"A":{"Type":"Pass","Assign":{"v":1},"Next":"B"},
			"B":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"v.$":"$v"},"Assign":{"v.$":"$.v"},
				"ResultSelector":{"v.$":"$.v","out.$":"$.out"},"Next":"C"},
			"C":{"Type":"Pass","Parameters":{"v.$":"$v"},"End":true}`), `{"items":[0]}`, h)
		<-x.Done()
		require.Equal(t, StatusFailed, x.Result().Status)

		h.answer = func(_ int, params *Object) (any, *Failure) {
			return obj("v", params.Value("v"), "out", int64(3)), nil
		}

		require.Equal(t, `[{"v":1}]`, succeeded(t, redrive(t, x)))
	})
}

// A child of type STANDARD keeps when it entered the state it goes on from, and
// how many events it has, to which the redrive adds one.
func Test_redriveChildKeepsItsState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		x := startRedrivable(t, distributedWork(typStandard, ``, `
			"A":{"Type":"Wait","Seconds":5,"Next":"B"},
			"B":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"s":10,
				"entered.$":"$$.State.EnteredTime","name.$":"$$.State.Name"},"End":true}`), `{"items":[0]}`, h)
		time.Sleep(7 * time.Second)
		require.True(t, x.Stop(nil, nil, time.Now()))

		left := x.redrive.left.progress.children.left[0]
		require.Equal(t, savedText(`0`), left.input)
		require.Equal(t, "B", left.state)

		events := left.events
		// MapIterationStarted, the Wait's two, TaskStateEntered, TaskScheduled
		// and TaskStarted.
		require.Equal(t, int32(6), events)

		x = redrive(t, x)
		time.Sleep(time.Second)
		require.True(t, x.Stop(nil, nil, time.Now()))
		require.Equal(t, events+3, x.redrive.left.progress.children.left[0].events)

		require.JSONEq(t, `[{"s":10,"entered":"2000-01-01T00:00:05.000000+00:00","name":"B"}]`,
			succeeded(t, redrive(t, x)))
	})
}

// The failures a redrive starts from are those since, so a map run that passed
// its threshold goes on, and fails when they pass it again.
func Test_redriveMapRunThreshold(t *testing.T) {
	const fields = `"MaxConcurrency":1,"ToleratedFailureCount":1,`

	for name, tt := range map[string]struct {
		// fails is how many calls for the items null, 3 and 4 fail in all.
		fails  int
		status string
		items  MapRunCounts
		output string
	}{
		"none again": {2, StatusSucceeded, MapRunCounts{Succeeded: 5, ResultsWritten: 5, Total: 5}, fiveItems},
		"as many as it tolerates": {
			3, StatusSucceeded,
			MapRunCounts{Succeeded: 4, ResultsWritten: 4, Failed: 1, Total: 5},
			`[0,null,{"k":[2.0,null]},3,4]`,
		},
		"more": {4, StatusFailed, MapRunCounts{Succeeded: 2, ResultsWritten: 2, Failed: 2, Total: 4}, ``},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newWorkHost()
				h.answer = (&answers{times: tt.fails, id: "B", in: []string{Compact(nil), "3", "4"}}).answer

				x := startRedrivable(t, distributedWork(typStandard, fields, twoTasks), fiveInput, h)
				<-x.Done()
				require.Equal(t, statesExceedTolerance, *x.Result().Error)
				require.Equal(t, MapRunCounts{Succeeded: 2, ResultsWritten: 2, Failed: 2, Total: 4}, onlyRun(t, x).Items)

				n := redrive(t, x)
				time.Sleep(time.Second / 2)
				synctest.Wait()
				require.Equal(t, MapRunCounts{
					Succeeded: 2, ResultsWritten: 2, Running: 1, PendingRedrive: 1, Total: 4,
				}, onlyRun(t, n).Items)

				<-n.Done()
				require.Equal(t, tt.status, n.Result().Status)
				require.Equal(t, tt.items, onlyRun(t, n).Items)
				require.Equal(t, tt.items, onlyRun(t, n).Executions)

				if tt.output != "" {
					require.Equal(t, tt.output, Compact(n.Result().Output))
				}
			})
		})
	}
}

// A map run that ends before it has opened every child that was to run again
// counts those as what they were.
func Test_redriveMapRunCountsWhatIsLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		h.answer = (&answers{times: 2, id: "B", in: []string{"0", "1"}}).answer

		x := startRedrivable(t, distributedWork(typStandard, `"ToleratedFailureCount":2,`, twoTasks),
			`{"items":[0,1,2,3]}`, h)
		synctest.Wait()
		require.True(t, x.UpdateMapRun(onlyRun(t, x).ARN, MapRunUpdate{MaxConcurrency: new(int64(1))}))
		require.True(t, x.Stop(nil, nil, time.Now()))
		require.Equal(t, MapRunCounts{Aborted: 4, Total: 4}, onlyRun(t, x).Items)

		// One at a time from here on.
		x = redrive(t, x)
		synctest.Wait()
		require.Equal(t, int64(1), onlyRun(t, x).MaxConcurrency)
		require.Equal(t, MapRunCounts{Running: 1, PendingRedrive: 3, Total: 4}, onlyRun(t, x).Items)
		require.True(t, x.Stop(nil, nil, time.Now()))
		require.Equal(t, MapRunCounts{Aborted: 4, Total: 4}, onlyRun(t, x).Items)

		// The items 0 and 1 fail, which the state tolerates.
		x = redrive(t, x)
		time.Sleep(4500 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, MapRunCounts{Running: 1, Failed: 2, PendingRedrive: 1, Total: 4}, onlyRun(t, x).Items)
		require.True(t, x.Stop(nil, nil, time.Now()))
		require.Equal(t, MapRunCounts{Aborted: 2, Failed: 2, Total: 4}, onlyRun(t, x).Items)

		// And count as failed again when the run stops before it opens them.
		x = redrive(t, x)
		time.Sleep(500 * time.Millisecond)
		require.True(t, x.Stop(nil, nil, time.Now()))
		require.Equal(t, MapRunCounts{Aborted: 3, Failed: 1, Total: 4}, onlyRun(t, x).Items)

		x = redrive(t, x)
		require.Equal(t, `[0,1,2,3]`, succeeded(t, x))
		require.Equal(t, int32(4), onlyRun(t, x).Redrives)
		require.Equal(t, MapRunCounts{Succeeded: 4, ResultsWritten: 4, Total: 4}, onlyRun(t, x).Items)
	})
}
