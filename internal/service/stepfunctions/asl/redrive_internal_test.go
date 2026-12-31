package asl

import (
	"context"
	"fmt"
	"maps"
	"math"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/stretchr/testify/require"
)

// errE is the error the tasks of these tests fail with.
const errE = "E"

// workHost runs test:call tasks that take the seconds their parameter "s"
// names and return their parameters, and keeps what became of each call.
type workHost struct {
	fakeHost

	mu sync.Mutex
	// done counts the calls that came to their end by their parameters, and
	// calls all of them.
	done  map[string]int
	calls int
	// answer replaces the answer of the call numbered n, from 1, when it is set
	// and does not return nil for both.
	answer func(n int, params *Object) (any, *Failure)
	// tokens are the callbacks the tasks registered.
	tokens []*Callback
}

func newWorkHost() *workHost { return &workHost{done: map[string]int{}} }

func (h *workHost) Call(ctx context.Context, call *ServiceCall) (any, error) {
	h.mu.Lock()
	h.calls++
	n := h.calls
	h.mu.Unlock()

	params, _ := call.Parameters.(*Object)

	if s, ok := toFloat(params.Value("s")); ok {
		select {
		case <-time.After(time.Duration(s * float64(time.Second))):
		case <-ctx.Done():
			return nil, ctx.Err() //nolint:wrapcheck // The engine asks for the context's error as it is.
		}
	}

	if h.answer != nil {
		out, fl := h.answer(n, params)
		if fl != nil {
			return nil, fl
		}

		if out != nil {
			return out, nil
		}
	}

	h.mu.Lock()
	h.done[Compact(params)]++
	h.mu.Unlock()

	return params, nil
}

func (h *workHost) Register(c *Callback) func() {
	h.tokens = append(h.tokens, c)

	return func() {}
}

func (h *workHost) called() int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.calls
}

func (h *workHost) finished() map[string]int {
	h.mu.Lock()
	defer h.mu.Unlock()

	return maps.Clone(h.done)
}

// failCall fails the call numbered n, a moment after the calls that end when it
// does, whose answers would come to nothing if it was first.
func failCall(n int) func(int, *Object) (any, *Failure) {
	return func(at int, _ *Object) (any, *Failure) {
		if at != n {
			return nil, nil
		}

		time.Sleep(100 * time.Millisecond)

		return nil, &Failure{Event: evTaskFailed, Name: new(errE), Cause: new("call failed")}
	}
}

// startRedrivable is startOn for an execution that can be redriven.
func startRedrivable(t *testing.T, definition, input string, host Host) *Execution {
	t.Helper()

	return Start(redrivable(t, definition, input, host))
}

func redrivable(t *testing.T, definition, input string, host Host) Config {
	t.Helper()

	prog, err := ParseProgram(definition)
	require.NoError(t, err)

	return Config{
		Program: prog, Host: host, ARN: testExecution,
		Name: "e", MachineARN: testMachine, MachineName: "m",
		Input: mustJSON(t, input), Start: time.Now(), Redrivable: true,
	}
}

func redrive(t *testing.T, x *Execution) *Execution {
	t.Helper()

	<-x.Done()

	n, err := x.Redrive(time.Now())
	require.NoError(t, err)

	return n
}

// chainFrom is the history of x from the event first on, as id, the id of the
// event it follows and type, one event a line.
func chainFrom(x *Execution, first int) string {
	var b strings.Builder
	for _, ev := range x.History()[first-1:] {
		fmt.Fprintf(&b, "%d %d %s\n", *ev.Id, *ev.PreviousEventId, *ev.Type)
	}

	return b.String()
}

// countOnce counts the events of a history that no redrive may add to: those
// of the states entered and exited and of the attempts started, by what they
// are of.
func countOnce(x *Execution) map[string]int {
	counts := map[string]int{}

	for _, ev := range x.History() {
		typ := *ev.Type

		switch {
		case ev.StateEnteredEventDetails != nil:
			counts[typ+" "+*ev.StateEnteredEventDetails.Name+" "+*ev.StateEnteredEventDetails.Input]++
		case ev.StateExitedEventDetails != nil:
			d := ev.StateExitedEventDetails
			counts[typ+" "+*d.Name+" "+*d.Output+fmt.Sprint(d.AssignedVariables)]++
		case ev.MapIterationStartedEventDetails != nil:
			counts[fmt.Sprint(typ, *ev.MapIterationStartedEventDetails.Index)]++
		case ev.MapIterationSucceededEventDetails != nil:
			counts[fmt.Sprint(typ, *ev.MapIterationSucceededEventDetails.Index)]++
		case strings.HasSuffix(typ, "StateStarted") || typ == "TaskSucceeded":
			counts[typ]++
		default:
		}
	}

	return counts
}

// The machines a redrive is compared with a run nothing interrupted: a
// Parallel state that holds a chain of tasks, an inline Map of two items at a
// time, a branch that ends at once, and a Wait before a Parallel of its own,
// with variables of the machine, of the state, of the items and of a Map in the
// nested Parallel. Both do the same work.
const (
	pathWork = `{"StartAt":"Set","States":{
	"Set":{"Type":"Pass","Assign":{"base":"b","n":1.0},"Next":"Again"},
	"Again":{"Type":"Pass","Assign":{"n.$":"States.MathAdd(2, 3)"},"Next":"Par"},
	"Par":{"Type":"Parallel","ResultPath":"$.par","Assign":{"first.$":"$[0]"},"Next":"Last","Branches":[
		{"StartAt":"A1","States":{
			"A1":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"id":"A1","s":1,"in.$":"$.x"},
				"Assign":{"a.$":"$.in"},"Next":"A2"},
			"A2":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"id":"A2","s":2,"a.$":"$a",
				"n.$":"$n"},"End":true}}},
		{"StartAt":"M","States":{"M":{"Type":"Map","ItemsPath":"$.items","MaxConcurrency":2,"End":true,
			"ItemSelector":{"i.$":"$$.Map.Item.Index","v.$":"$$.Map.Item.Value","base.$":"$base"},
			"ItemProcessor":{"StartAt":"I1","States":{
			"I1":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"id":"I1","s":1,"in.$":"$"},
				"Assign":{"seen.$":"$.in.v"},"Next":"I2"},
			"I2":{"Type":"Pass","OutputPath":"$.in","Next":"I3"},
			"I3":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true,"Parameters":{"id":"I3","s":1,
				"seen.$":"$seen","at.$":"$$.Map.Item.Index","in.$":"$","base.$":"$base"}}}}}}},
		{"StartAt":"B","States":{"B":{"Type":"Pass","Result":[1,2.0],"End":true}}},
		{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":1,"Next":"In"},
			"In":{"Type":"Parallel","End":true,"Branches":[
				{"StartAt":"N1","States":{"N1":{"Type":"Task","Resource":"arn:aws:states:::test:call",
					"Parameters":{"id":"N1","s":1},"End":true}}},
				{"StartAt":"NM","States":{"NM":{"Type":"Map","ItemsPath":"$.items","End":true,"MaxConcurrency":1,
					"ItemProcessor":{"StartAt":"N2","States":{"N2":{"Type":"Task","Resource":"arn:aws:states:::test:call",
					"Parameters":{"id":"N2","s":0.5,"v.$":"$"},"End":true}}}}}}]}}}]},
	"Last":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"id":"L","s":1,"first.$":"$first",
		"n.$":"$n","all.$":"$"},"End":true}}}`

	queryWork = `{"QueryLanguage":"JSONata","StartAt":"Set","States":{
	"Set":{"Type":"Pass","Assign":{"base":"b","n":1.5},"Next":"Again"},
	"Again":{"Type":"Pass","Assign":{"n":"{% $n + 3.5 %}"},"Next":"Par"},
	"Par":{"Type":"Parallel","Arguments":{"x":"{% $states.input.x %}","items":"{% $states.input.items %}"},
		"Output":{"par":"{% $states.result %}"},"Assign":{"first":"{% $states.result[0] %}"},"Next":"Last","Branches":[
		{"StartAt":"A1","States":{
			"A1":{"Type":"Task","Resource":"arn:aws:states:::test:call",
				"Arguments":{"id":"A1","s":1,"in":"{% $states.input.x %}"},
				"Assign":{"a":"{% $states.result.in %}"},"Next":"A2"},
			"A2":{"Type":"Task","Resource":"arn:aws:states:::test:call","Arguments":{"id":"A2","s":2,"a":"{% $a %}",
				"n":"{% $n %}"},"End":true}}},
		{"StartAt":"M","States":{"M":{"Type":"Map","Items":"{% $states.input.items %}","MaxConcurrency":2,"End":true,
			"ItemSelector":{"i":"{% $states.context.Map.Item.Index %}","v":"{% $states.context.Map.Item.Value %}",
				"base":"{% $base %}"},
			"ItemProcessor":{"StartAt":"I1","States":{
			"I1":{"Type":"Task","Resource":"arn:aws:states:::test:call",
				"Arguments":{"id":"I1","s":1,"in":"{% $states.input %}"},
				"Assign":{"seen":"{% $states.result.in.v %}"},"Next":"I2"},
			"I2":{"Type":"Pass","Output":"{% $states.input.in %}","Next":"I3"},
			"I3":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true,"Arguments":{"id":"I3","s":1,
				"seen":"{% $seen %}","at":"{% $states.context.Map.Item.Index %}","in":"{% $states.input %}",
				"base":"{% $base %}"}}}}}}},
		{"StartAt":"B","States":{"B":{"Type":"Pass","Output":[1,2.0],"End":true}}},
		{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":1,"Next":"In"},
			"In":{"Type":"Parallel","End":true,"Branches":[
				{"StartAt":"N1","States":{"N1":{"Type":"Task","Resource":"arn:aws:states:::test:call",
					"Arguments":{"id":"N1","s":1},"End":true}}},
				{"StartAt":"NM","States":{"NM":{"Type":"Map","Items":"{% $states.input.items %}","End":true,
					"MaxConcurrency":1,"ItemProcessor":{"StartAt":"N2","States":{"N2":{"Type":"Task",
					"Resource":"arn:aws:states:::test:call",
					"Arguments":{"id":"N2","s":0.5,"v":"{% $states.input %}"},"End":true}}}}}}]}}}]},
	"Last":{"Type":"Task","Resource":"arn:aws:states:::test:call","Arguments":{"id":"L","s":1,
		"first":"{% $first %}","n":"{% $n %}","all":"{% $states.input %}"},"End":true}}}`

	workInput = `{"x":{"big":9007199254740993,"text":"a\"\\\u00e9\ud83d\ude00"},"items":[10,"20",{"k":[null,3.0]}]}`
	// workCalls is how many tasks either machine calls.
	workCalls = 2 + 3*2 + 1 + 3 + 1
)

// An execution cut short and redriven, wherever that was, comes to what one
// that nothing interrupted comes to, with every state entered and exited and
// every attempt started once, and no task that had finished called again.
func Test_redriveComesToTheSame(t *testing.T) {
	for language, definition := range map[string]string{JSONPath: pathWork, JSONata: queryWork} {
		var (
			want   Result
			events map[string]int
			calls  map[string]int
		)

		synctest.Test(t, func(t *testing.T) {
			h := newWorkHost()
			x := startRedrivable(t, definition, workInput, h)
			<-x.Done()

			want, events, calls = x.Result(), countOnce(x), h.finished()
			require.Equal(t, StatusSucceeded, want.Status, "%v", want.Cause)
			require.Equal(t, workCalls, h.called())
		})

		same := func(t *testing.T, x *Execution, h *workHost) {
			t.Helper()

			<-x.Done()

			got := x.Result()
			require.Equal(t, StatusSucceeded, got.Status)
			require.Equal(t, Compact(want.Output), Compact(got.Output))
			require.Equal(t, calls, h.finished())
			require.Equal(t, events, countOnce(x))

			for i, ev := range x.History() {
				require.Equal(t, int64(i+1), *ev.Id)
				require.Less(t, *ev.PreviousEventId, *ev.Id)
			}
		}

		for call := 1; call <= workCalls; call++ {
			t.Run(fmt.Sprintf("%s/call=%d", language, call), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := newWorkHost()
					h.answer = failCall(call)
					x := startRedrivable(t, definition, workInput, h)
					n := redrive(t, x)

					require.Equal(t, StatusFailed, x.Result().Status)
					same(t, n, h)
				})
			})
		}

		// A stop at each quarter of a second, and a second one a while after the
		// redrive, both between the ends of any two tasks.
		for at := 125 * time.Millisecond; at < 6*time.Second; at += 250 * time.Millisecond {
			t.Run(fmt.Sprintf("%s/stop=%s", language, at), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := newWorkHost()
					x := startRedrivable(t, definition, workInput, h)

					for _, wait := range []time.Duration{at, 700 * time.Millisecond} {
						time.Sleep(wait)
						synctest.Wait()

						if !x.Stop(nil, nil, time.Now()) {
							break
						}

						require.Equal(t, StatusAborted, x.Result().Status)

						x = redrive(t, x)
					}

					same(t, x, h)
				})
			})
		}

		t.Run(language+"/timeout", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newWorkHost()
				timed := strings.Replace(definition, `"StartAt"`, `"TimeoutSeconds":3,"StartAt"`, 1)
				x := startRedrivable(t, timed, workInput, h)

				redrives := 0
				for ; ; redrives++ {
					<-x.Done()

					if x.Result().Status == StatusSucceeded {
						break
					}

					require.Equal(t, StatusTimedOut, x.Result().Status)

					// The tasks that end as the time runs out may or may not have.
					time.Sleep(time.Millisecond)

					x = redrive(t, x)
				}

				require.Positive(t, redrives)
				require.Equal(t, redrives, x.Result().Redrives)
				require.Equal(t, Compact(want.Output), Compact(x.Result().Output))
			})
		})
	}
}

// What the state an execution ended in does after a redrive, and the events
// that shows: those from ExecutionRedriven on.
func Test_redriveStates(t *testing.T) {
	const (
		task       = `"Type":"Task","Resource":"arn:aws:states:::test:call"`
		waitEnds   = "4 3 ExecutionRedriven\n5 4 WaitStateExited\n6 5 ExecutionSucceeded\n"
		failsAgain = "4 3 ExecutionRedriven\n5 4 ExecutionFailed\n"
	)

	stop := func(at time.Duration) func(*Execution) {
		return func(x *Execution) {
			time.Sleep(at)
			synctest.Wait()
			x.Stop(nil, nil, time.Now())
		}
	}

	cases := []struct {
		name, definition, input string
		// fails is the task call that fails, and cut what ends the execution
		// otherwise.
		fails int
		cut   func(*Execution)
		ended string
		// first is the id of ExecutionRedriven.
		first  int
		events string
		status string
		// elapsed is how long the redriven run took.
		elapsed time.Duration
	}{
		{
			name: "Task failed", definition: `{"StartAt":"S","States":{"S":{` + task + `,"End":true}}}`, fails: 1,
			ended: StatusFailed, first: 7, status: StatusSucceeded,
			events: "7 6 ExecutionRedriven\n8 7 TaskScheduled\n9 8 TaskStarted\n10 9 TaskSucceeded\n" +
				"11 10 TaskStateExited\n12 11 ExecutionSucceeded\n",
		},
		{
			name: "Task stopped", cut: stop(time.Second), ended: StatusAborted, first: 6, status: StatusSucceeded,
			definition: `{"StartAt":"S","States":{"S":{` + task + `,"Parameters":{"s":2},"End":true}}}`,
			events: "6 5 ExecutionRedriven\n7 6 TaskScheduled\n8 7 TaskStarted\n9 8 TaskSucceeded\n" +
				"10 9 TaskStateExited\n11 10 ExecutionSucceeded\n",
			elapsed: 2 * time.Second,
		},
		{
			// The machine's time starts afresh, and runs out again.
			name: "Task timed out", ended: StatusTimedOut, first: 6, status: StatusTimedOut, elapsed: 3 * time.Second,
			definition: `{"TimeoutSeconds":3,"StartAt":"S","States":{"S":{` + task + `,"Parameters":{"s":4},"End":true}}}`,
			events:     "6 5 ExecutionRedriven\n7 6 TaskScheduled\n8 7 TaskStarted\n9 8 ExecutionTimedOut\n",
		},
		{
			name: "Task stopped between retries", cut: stop(5 * time.Second), fails: 1, ended: StatusAborted, first: 7,
			definition: `{"StartAt":"S","States":{"S":{` + task + `,"End":true,
				"Retry":[{"ErrorEquals":["E"],"IntervalSeconds":10}]}}}`,
			status: StatusSucceeded,
			events: "7 6 ExecutionRedriven\n8 7 TaskScheduled\n9 8 TaskStarted\n10 9 TaskSucceeded\n" +
				"11 10 TaskStateExited\n12 11 ExecutionSucceeded\n",
		},
		{
			name: "Wait of seconds stopped", cut: stop(3 * time.Second), ended: StatusAborted, first: 4,
			definition: `{"StartAt":"S","States":{"S":{"Type":"Wait","Seconds":10,"End":true}}}`,
			events:     waitEnds,
			status:     StatusSucceeded, elapsed: 10 * time.Second,
		},
		{
			name: "Wait timed out", ended: StatusTimedOut, first: 4, status: StatusTimedOut, elapsed: 5 * time.Second,
			definition: `{"TimeoutSeconds":5,"StartAt":"S","States":{"S":{"Type":"Wait","Seconds":10,"End":true}}}`,
			events:     "4 3 ExecutionRedriven\n5 4 ExecutionTimedOut\n",
		},
		{
			// It is 2000-01-01T00:00:00Z when a bubble starts. The redrive comes
			// a minute after the stop.
			name: "Wait until a time that has passed", cut: stop(3 * time.Second), ended: StatusAborted, first: 4,
			definition: `{"StartAt":"S","States":{"S":{"Type":"Wait","Timestamp":"2000-01-01T00:00:10Z","End":true}}}`,
			events:     waitEnds,
			status:     StatusSucceeded,
		},
		{
			name: "Wait until a time to come", cut: stop(3 * time.Second), ended: StatusAborted, first: 4,
			definition: `{"StartAt":"S","States":{"S":{"Type":"Wait","TimestampPath":"$.at","End":true}}}`,
			input:      `{"at":"2000-01-01T00:02:03Z"}`,
			events:     waitEnds,
			status:     StatusSucceeded, elapsed: time.Minute,
		},
		{
			name: "Choice failed", ended: StatusFailed, first: 4, status: StatusFailed,
			definition: `{"StartAt":"S","States":{"S":{"Type":"Choice","Choices":[{"Variable":"$.no","IsPresent":true,
				"Next":"P"}]},"P":{"Type":"Pass","End":true}}}`,
			events: failsAgain,
		},
		{
			name: "Fail", ended: StatusFailed, first: 6, status: StatusFailed,
			definition: `{"StartAt":"P","States":{"P":{"Type":"Pass","Next":"S"},"S":{"Type":"Fail","Error":"E"}}}`,
			events:     "6 5 ExecutionRedriven\n7 6 FailStateEntered\n8 7 ExecutionFailed\n",
		},
		{
			name: "Pass failed", ended: StatusFailed, first: 4, status: StatusFailed,
			definition: `{"StartAt":"S","States":{"S":{"Type":"Pass","OutputPath":"$.none","End":true}}}`,
			events:     failsAgain,
		},
		{
			name: "Pass failed in JSONata", ended: StatusFailed, first: 5, status: StatusFailed,
			definition: `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Pass","Output":"{% $none %}",
				"End":true}}}`,
			events: "5 4 ExecutionRedriven\n6 5 EvaluationFailed\n7 6 ExecutionFailed\n",
		},
		{
			name: "Succeed failed", ended: StatusFailed, first: 4, status: StatusFailed,
			definition: `{"StartAt":"S","States":{"S":{"Type":"Succeed","OutputPath":"$.none"}}}`,
			events:     failsAgain,
		},
		{
			// The branch that ended is not run again, nor the state started.
			name: "Parallel failed", fails: 1, ended: StatusFailed, first: 12, status: StatusSucceeded,
			definition: `{"StartAt":"S","States":{"S":{"Type":"Parallel","End":true,"Branches":[
				{"StartAt":"A","States":{"A":{"Type":"Pass","End":true}}},
				{"StartAt":"B","States":{"B":{` + task + `,"End":true}}}]}}}`,
			events: "12 11 ExecutionRedriven\n13 12 TaskScheduled\n14 13 TaskStarted\n15 14 TaskSucceeded\n" +
				"16 15 TaskStateExited\n17 16 ParallelStateSucceeded\n18 16 ParallelStateExited\n" +
				"19 18 ExecutionSucceeded\n",
		},
		{
			// Every branch ended, and what the state made of them failed.
			name: "Parallel failed after its branches", ended: StatusFailed, first: 8, status: StatusFailed,
			definition: `{"StartAt":"S","States":{"S":{"Type":"Parallel","ResultSelector":{"x.$":"$.none"},"End":true,
				"Branches":[{"StartAt":"A","States":{"A":{"Type":"Pass","End":true}}}]}}}`,
			events: "8 7 ExecutionRedriven\n9 8 ParallelStateSucceeded\n10 8 ExecutionFailed\n",
		},
		{
			// The second item failed and the third had not begun.
			name: "Map failed", fails: 2, ended: StatusFailed, first: 19, status: StatusSucceeded, input: `[1,2,3]`,
			definition: `{"StartAt":"S","States":{"S":{"Type":"Map","MaxConcurrency":1,"End":true,"ItemProcessor":{
				"StartAt":"T","States":{"T":{` + task + `,"End":true}}}}}}`,
			events: "19 18 ExecutionRedriven\n20 19 TaskScheduled\n21 20 TaskStarted\n22 21 TaskSucceeded\n" +
				"23 22 TaskStateExited\n24 23 MapIterationSucceeded\n25 23 MapIterationStarted\n" +
				"26 25 TaskStateEntered\n27 26 TaskScheduled\n28 27 TaskStarted\n29 28 TaskSucceeded\n" +
				"30 29 TaskStateExited\n31 30 MapIterationSucceeded\n32 31 MapStateSucceeded\n33 31 MapStateExited\n" +
				"34 33 ExecutionSucceeded\n",
		},
		{
			name: "Map stopped", cut: stop(3 * time.Second), ended: StatusAborted, first: 8, status: StatusSucceeded,
			definition: `{"StartAt":"S","States":{"S":{"Type":"Map","MaxConcurrency":1,"End":true,"ItemProcessor":{
				"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":5,"End":true}}}}}}`,
			input: one, elapsed: 5 * time.Second,
			events: "8 7 ExecutionRedriven\n9 8 WaitStateExited\n10 9 MapIterationSucceeded\n11 10 MapStateSucceeded\n" +
				"12 10 MapStateExited\n13 12 ExecutionSucceeded\n",
		},
		{
			// The ItemSelector runs again for an item that failed in it.
			name: "Map failed in its ItemSelector", ended: StatusFailed, first: 8, status: StatusFailed, input: one,
			definition: `{"StartAt":"S","States":{"S":{"Type":"Map","ItemSelector":{"x.$":"$.none"},"End":true,
				"ItemProcessor":{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}}}}}`,
			events: "8 7 ExecutionRedriven\n9 8 MapIterationFailed\n10 8 MapStateFailed\n11 10 ExecutionFailed\n",
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newWorkHost()
				if tt.fails > 0 {
					h.answer = failCall(tt.fails)
				}

				if tt.input == "" {
					tt.input = `{}`
				}

				x := startRedrivable(t, tt.definition, tt.input, h)
				if tt.cut != nil {
					tt.cut(x)
				}

				<-x.Done()
				require.Equal(t, tt.ended, x.Result().Status, chainFrom(x, 1))
				time.Sleep(time.Minute)

				before := chainFrom(x, 1)
				start := time.Now()
				n := redrive(t, x)
				<-n.Done()

				require.Equal(t, tt.events, chainFrom(n, tt.first), before)
				require.Equal(t, tt.status, n.Result().Status)
				require.Equal(t, tt.elapsed, time.Since(start))
				require.Equal(t, before, chainFrom(x, 1), "the run before keeps its history as it was")
				require.Equal(t, int32(1), *n.History()[tt.first-1].ExecutionRedrivenEventDetails.RedriveCount)
			})
		})
	}
}

// passes are n Pass states before the state named last, S0 the first of them,
// each of which assigns its number to v.
func passes(n int, last string) string {
	var b strings.Builder

	for i := range n {
		next := "S" + itoa(int64(i+1))
		if i == n-1 {
			next = last
		}

		fmt.Fprintf(&b, `"S%d":{"Type":"Pass","Result":%d,"Assign":{"v":%d},"Next":"%s"},`, i, i, i, next)
	}

	return b.String()
}

// stopBetween runs a definition and stops it after its first stepBudget states,
// where the execution yields before it enters the next.
func stopBetween(t *testing.T, definition, input string) *Execution {
	t.Helper()

	cfg := redrivable(t, definition, input, newWorkHost())

	var (
		x       *Execution
		once    sync.Once
		started = make(chan struct{})
		stopped = make(chan struct{})
	)

	// The events of the first states are delivered with no lock held, before
	// the next state is entered.
	cfg.OnEvents = func([]*sfnapi.HistoryEvent) {
		<-started
		once.Do(func() {
			go func() {
				defer close(stopped)
				x.Stop(nil, nil, time.Now())
			}()

			// Stop waits for this function once it has halted x, so there is no
			// sleeping until then.
			for {
				x.mu.Lock()
				halted := x.halt != haltNone
				x.mu.Unlock()

				if halted {
					return
				}

				runtime.Gosched()
			}
		})
	}

	x = Start(cfg)

	close(started)
	<-stopped

	require.Equal(t, StatusAborted, x.Result().Status)

	history := x.History()
	require.Equal(t, "PassStateExited", *history[len(history)-2].Type)

	return x
}

// A state that ends while the execution yields between two of them is not run
// again: the redrive enters the next one with its output. A distributed Map
// that was not entered yet does not stand in the way.
func Test_redriveBetweenStates(t *testing.T) {
	for name, tt := range map[string]struct{ last, want string }{
		"a Pass": {
			`"L":{"Type":"Pass","Parameters":{"in.$":"$","v.$":"$v"},"End":true}`, `{"in":63,"v":63}`,
		},
		"a distributed Map": {
			`"L":{"Type":"Map","ItemsPath":"$$.Execution.Input.items","ItemProcessor":{"ProcessorConfig":{
				"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}},
				"End":true}`, `[1,2]`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := stopBetween(t, `{"StartAt":"S0","States":{`+passes(stepBudget, "L")+tt.last+`}}`, `{"items":[1,2]}`)
				n := redrive(t, x)
				<-n.Done()

				require.Equal(t, tt.want, Compact(n.Result().Output))

				for event, count := range countOnce(n) {
					require.Equal(t, 1, count, event)
				}
			})
		})
	}
}

// A stop can come before the first turn of a run, and the redrive after it
// starts where that run would have: at the start of the program, or where the
// one before it ended.
func Test_redriveBeforeTheFirstState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		h.answer = failCall(1)

		x := newExecution(redrivable(t, `{"StartAt":"S","States":{"S":{"Type":"Parallel","End":true,"Branches":[
			{"StartAt":"A","States":{"A":{"Type":"Pass","Result":1,"End":true}}},
			{"StartAt":"B","States":{"B":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true}}}]}}}`,
			aOne, h))
		require.True(t, x.Stop(nil, nil, time.Now()))
		x.turn(x.begin)
		require.Equal(t, "1 0 ExecutionStarted\n2 0 ExecutionAborted\n", chainFrom(x, 1))

		failed := redrive(t, x)
		<-failed.Done()
		require.Equal(t, StatusFailed, failed.Result().Status)

		// The same as Redrive, but for the goroutine.
		again := newExecution(failed.cfg)
		again.events, again.redrive = failed.events, &redriveState{count: 2, left: failed.redrive.left}

		_, err := again.Redrive(time.Now())
		require.ErrorIs(t, err, errNothingLeft, "a run that has not begun is not over")
		require.True(t, again.Stop(nil, nil, time.Now()))
		again.turn(again.goOn)
		require.Equal(t, StatusAborted, again.Result().Status)

		n := redrive(t, again)
		<-n.Done()
		require.Equal(t, `[1,{}]`, Compact(n.Result().Output))
		require.Equal(t, 1, countOnce(n)["ParallelStateStarted"])
		require.Equal(t, 1, countOnce(n)[`PassStateEntered A {"a":1}`])
	})
}

// A state whose output passes AWS's limit runs whole again, as a new attempt.
// One that fails for another reason does not.
func Test_redriveAfterDataLimit(t *testing.T) {
	const (
		branches = `"Branches":[
			{"StartAt":"A","States":{"A":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true}}},
			{"StartAt":"B","States":{"B":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true}}}]`
		items = `"ItemProcessor":{"StartAt":"A","States":{
			"A":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true}}}`
	)

	// Two answers of large come to more than a state may hand on, and to more
	// than a variable may hold.
	large := strings.Repeat("x", maxStateBytes*2/3)

	cases := []struct {
		name, state, started string
		// stop stops the execution while the state waits to try again.
		stop bool
	}{
		{name: typeParallel, state: `"Type":"Parallel",` + branches, started: typeParallel + "StateStarted"},
		{name: typeMap, state: `"Type":"Map",` + items, started: typeMap + "StateStarted"},
		{
			name: "Parallel whose Assign fails", started: typeParallel + "StateStarted",
			state: `"Type":"Parallel","Assign":{"v.$":"$"},"ResultPath":null,` + branches,
		},
		{
			name: "Parallel stopped before a retry", started: typeParallel + "StateStarted", stop: true,
			state: `"Type":"Parallel","Assign":{"v.$":"$"},"ResultPath":null,
				"Retry":[{"ErrorEquals":["States.ALL"],"IntervalSeconds":9}],` + branches,
		},
		{
			name: "Map in JSONata", started: typeMap + "StateStarted",
			state: `"Type":"Map","QueryLanguage":"JSONata","Output":"{% $states.result %}",` + items,
		},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newWorkHost()
				h.answer = func(n int, _ *Object) (any, *Failure) {
					if n <= 2 {
						return large, nil
					}

					return int64(n), nil
				}

				x := startRedrivable(t, `{"StartAt":"S","States":{"S":{`+tt.state+`,"End":true}}}`, `[1,1]`, h)
				if tt.stop {
					time.Sleep(time.Second)
					synctest.Wait()
					require.True(t, x.Stop(nil, nil, time.Now()))
				} else {
					<-x.Done()
					require.Equal(t, statesDataLimit, *x.Result().Error)
				}

				start := time.Now()
				n := redrive(t, x)
				<-n.Done()

				require.Equal(t, StatusSucceeded, n.Result().Status)
				require.Equal(t, start, time.Now(), "the first attempt after the redrive is a whole one")
				require.Equal(t, 4, h.called(), "both ran again")
				require.Equal(t, 2, countOnce(n)[tt.started])
				require.Equal(t, 1, countOnce(n)[strings.TrimSuffix(tt.started, "Started")+"Entered S [1,1]"])
			})
		})
	}
}

// What a Parallel state came to is not taken for that of the next one.
func Test_redriveOfTheNextParallel(t *testing.T) {
	const branches = `"Type":"Parallel","Branches":[
		{"StartAt":"A","States":{"A":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"in.$":"$"},
			"End":true}}},
		{"StartAt":"B","States":{"B":{"Type":"Pass","End":true}}}]`

	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		x := startRedrivable(t, `{"StartAt":"P","States":{"P":{`+branches+`,"Next":"W"},
			"W":{"Type":"Wait","Seconds":5,"Next":"Q"},"Q":{`+branches+`,"End":true}}}`, `1`, h)
		time.Sleep(time.Second)
		synctest.Wait()
		require.True(t, x.Stop(nil, nil, time.Now()))

		n := redrive(t, x)
		<-n.Done()
		require.JSONEq(t, `[{"in":[{"in":1},1]},[{"in":1},1]]`, Compact(n.Result().Output))
		require.Equal(t, 2, h.called())
	})
}

// A state whose branch or item passed the limit goes on with the others.
func Test_redriveAfterDataLimitInside(t *testing.T) {
	const (
		double = `{"Type":"Pass","Parameters":{"a.$":"$.v","b.$":"$.v"},"End":true}`
		task   = `{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"s":1},"End":true}`
	)

	for name, state := range map[string]string{
		typeParallel: `"Type":"Parallel","Branches":[{"StartAt":"T","States":{"T":` + task + `}},
			{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":2,"Next":"D"},"D":` + double + `}}]`,
		typeMap: `"Type":"Map","ItemsPath":"$.items","ItemSelector":{"v.$":"$.v","i.$":"$$.Map.Item.Value"},"ItemProcessor":{
			"StartAt":"C","States":{"C":{"Type":"Choice","Choices":[{"Variable":"$.i","NumericEquals":0,"Next":"T"}],
			"Default":"W"},"T":` + task + `,"W":{"Type":"Wait","Seconds":2,"Next":"D"},"D":` + double + `}}`,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newWorkHost()
				x := startRedrivable(t, `{"StartAt":"S","States":{"S":{`+state+`,"End":true}}}`,
					`{"items":[0,1],"v":"`+strings.Repeat("x", maxStateBytes*2/3)+`"}`, h)
				n := redrive(t, x)
				<-n.Done()

				require.Equal(t, StatusFailed, n.Result().Status)
				require.Equal(t, 1, h.called())
				require.Equal(t, 1, countOnce(n)[name+"StateStarted"])
			})
		})
	}
}

// The Items of a Map state are evaluated again. When they come to another
// number the state runs whole, and when not only what is left of it.
func Test_redriveMapItemsChange(t *testing.T) {
	for name, tt := range map[string]struct {
		// items is how many items there are after the redrive.
		items string
		calls int
	}{
		"as many": {items: "2", calls: 3},
		"more":    {items: "3", calls: 5},
		"fewer":   {items: "1", calls: 3},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newWorkHost()
				h.answer = failCall(2)

				x := startRedrivable(t, `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Map",
					"MaxConcurrency":1,"Items":"{% [1..($exists($states.context.Execution.RedriveCount) ? `+tt.items+` : 2)] %}",
					"ItemProcessor":{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::test:call",
					"Arguments":{"i":"{% $states.input %}"},"End":true}}},"End":true}}}`, `{}`, h)
				n := redrive(t, x)
				<-n.Done()

				require.Equal(t, StatusSucceeded, n.Result().Status)
				require.Equal(t, tt.calls, h.called())

				want := `[{"i":1}]`
				for i := 2; tt.items >= itoa(int64(i)); i++ {
					want = strings.TrimSuffix(want, "]") + `,{"i":` + itoa(int64(i)) + `}]`
				}

				require.Equal(t, want, Compact(n.Result().Output))
			})
		})
	}
}

// Variables are those the state was entered with: what it assigned before it
// failed is gone, as it runs again.
func Test_redriveVariables(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Bad assigns n and then fails, as its OutputPath finds nothing.
		x := startRedrivable(t, `{"StartAt":"Set","States":{
			"Set":{"Type":"Pass","Assign":{"n":1,"kept":"k"},"Next":"Sum"},
			"Sum":{"Type":"Pass","Assign":{"n.$":"States.MathAdd($n, 1)"},"Next":"Bad"},
			"Bad":{"Type":"Pass","Assign":{"n.$":"States.MathAdd($n, 10)"},
				"Parameters":{"n.$":"$n","k.$":"$kept"},"OutputPath":"$.none","End":true}}}`, `{}`, newWorkHost())

		for range 3 {
			<-x.Done()
			require.Equal(t, map[string]string{"kept": `"k"`, "n": "1"},
				x.History()[2].StateExitedEventDetails.AssignedVariables, "an event stays as it was")
			require.Equal(t, StatusFailed, x.Result().Status)
			require.Equal(t, map[string]string{"kept": `"k"`, "n": "2"}, x.redrive.left.vars.texts)

			x = redrive(t, x)
		}

		<-x.Done()
		require.Equal(t, 3, x.Result().Redrives)
	})
}

// The size of the variables a redrive restores counts, and that of an item
// stops counting when the item ends.
func Test_redriveCountsVariables(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		h.answer = failCall(1)

		x := startRedrivable(t, `{"StartAt":"Set","States":{
			"Set":{"Type":"Pass","Assign":{"v":"0123456789"},"Next":"M"},
			"M":{"Type":"Map","ItemProcessor":{"StartAt":"I","States":{
				"I":{"Type":"Pass","Assign":{"i":[1,2]},"Next":"T"},
				"T":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"s":1},"End":true}}},"Next":"W"},
			"W":{"Type":"Wait","Seconds":10,"End":true}}}`, `[1]`, h)
		n := redrive(t, x)

		stored := func() int {
			synctest.Wait()
			n.mu.Lock()
			defer n.mu.Unlock()

			return *n.root.vars.stored
		}

		require.Equal(t, len(`"0123456789"`)+len(`[1, 2]`), stored())
		time.Sleep(2 * time.Second)
		require.Equal(t, len(`"0123456789"`), stored())
		<-n.Done()
	})
}

// What an execution keeps of its values is the text its history holds, or the
// value where the text does not read back as it.
func Test_readsBack(t *testing.T) {
	deep := func(n int) any {
		var v any = int64(1)
		for range n {
			v = []any{v}
		}

		return v
	}

	long := NewObject()
	for i := range 40 {
		long.Set(strings.Repeat("k", 40-i), int64(i))
	}

	for name, tt := range map[string]struct {
		v    any
		want bool
	}{
		"nothing":                   {nil, true},
		"a bool":                    {true, true},
		"the largest integer":       {int64(math.MaxInt64), true},
		"the smallest integer":      {int64(math.MinInt64), true},
		"an integer past 2^53":      {int64(1<<53 + 1), true},
		"a float that is whole":     {1.0, true},
		"a large whole float":       {1e22, true},
		"a float at the turn to e":  {1e16, true},
		"a small float":             {5e-324, true},
		"the largest float":         {math.MaxFloat64, true},
		"a float of many digits":    {0.1 + 0.2, true},
		"negative zero":             {math.Copysign(0, -1), true},
		"infinity":                  {math.Inf(1), false},
		"negative infinity":         {math.Inf(-1), false},
		"not a number":              {math.NaN(), false},
		"escapes":                   {"\"\\/\b\f\n\r\t\x00\x7f é \U0001f600 \ufffd </>", true},
		"JSON in a string":          {`{"a":"{\"b\":\"\\u00e9\\n\"}"}`, true},
		"a string not UTF-8":        {"a\xffb", false},
		"a name not UTF-8":          {obj("a\xffb", nil), false},
		"the order of names":        {long, true},
		"an empty object and array": {obj("o", NewObject(), "a", []any{}), true},
		"one infinity inside":       {obj("a", []any{int64(1), obj("b", math.Inf(1))}), false},
		"as deep as may be":         {deep(maxReadDepth), true},
		"too deep":                  {deep(maxReadDepth + 1), false},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tt.want, readsBack(tt.v))

			got, err := ParseJSON(Compact(tt.v))
			if tt.want {
				require.NoError(t, err)
				require.Equal(t, tt.v, got)
				require.Equal(t, Compact(tt.v), Compact(got), "a negative zero keeps its sign")
			} else if err == nil {
				require.NotEqual(t, tt.v, got)
			}
		})
	}
}

// Values whose text does not read back are kept as they are: as the input of
// the state, as a variable and as the output of a branch and an item.
func Test_redriveKeepsValues(t *testing.T) {
	// 1e999 is infinite, and a task can answer text that is not UTF-8.
	const definition = `{"StartAt":"Set","States":{
		"Set":{"Type":"Pass","Assign":{"inf.$":"$.inf","v.$":"$.inf"},"Next":"Again"},
		"Again":{"Type":"Pass","Assign":{"v":1},"Next":"Par"},
		"Par":{"Type":"Parallel","End":true,"Branches":[
			{"StartAt":"A","States":{"A":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true}}},
			{"StartAt":"M","States":{"M":{"Type":"Map","ItemsPath":"$.items","MaxConcurrency":1,"End":true,"ItemProcessor":{
				"StartAt":"I","States":{"I":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true}}}}}},
			{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":1,"Next":"T"},
				"T":{"Type":"Task","Resource":"arn:aws:states:::test:call",
				"Parameters":{"in.$":"$.inf","var.$":"$inf","v.$":"$v","fails":true},"End":true}}}]}}}`

	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		failed := false
		h.answer = func(_ int, params *Object) (any, *Failure) {
			if _, last := params.Get("fails"); !last {
				return "\xff", nil
			}

			if !failed {
				failed = true

				return nil, &Failure{Event: evTaskFailed, Name: new(errE)}
			}

			return nil, nil
		}

		x := startRedrivable(t, definition, `{"inf":1e999,"items":[1]}`, h)
		n := redrive(t, x)
		<-n.Done()

		require.Equal(t, StatusSucceeded, n.Result().Status)

		inf := math.Inf(1)
		last := obj("in", inf, "var", inf, "v", int64(1), "fails", true)
		require.Equal(t, []any{"\xff", []any{"\xff"}, last}, n.Result().Output)
	})
}

// A state whose output is too large keeps its input, not that output.
func Test_redriveKeepsTheInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := startRedrivable(t, `{"StartAt":"S","States":{"S":{"Type":"Pass","Parameters":{"a.$":"$.v","b.$":"$.v"},
			"End":true}}}`, `{"inf":1e999,"v":"`+strings.Repeat("x", maxStateBytes*2/3)+`"}`, newWorkHost())
		<-x.Done()

		require.Equal(t, statesDataLimit, *x.Result().Error)
		require.Equal(t, x.cfg.Input, x.redrive.left.input)
	})
}

// $$.Execution tells of the redrive once there is one.
func Test_redriveContextObject(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const definition = `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":5,"Next":"P"},
			"P":{"Type":"Pass","Parameters":{"c.$":"$$.Execution","entered.$":"$$.State.EnteredTime"},
				"OutputPath":"$.c","Next":"T"},
			"T":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"c.$":"$",
				"entered.$":"$$.State.EnteredTime","retries.$":"$$.State.RetryCount"},"OutputPath":"$","End":true}}}`

		h := newWorkHost()
		h.answer = func(n int, _ *Object) (any, *Failure) {
			if n == 1 {
				return nil, &Failure{Event: evTaskFailed, Name: new(errE)}
			}

			return nil, nil
		}

		x := startRedrivable(t, definition, `{}`, h)
		<-x.Done()
		require.Contains(t, *x.History()[4].StateExitedEventDetails.Output, `"StartTime":"2000-01-01T00:00:00.000Z"}`)

		time.Sleep(time.Minute)

		n := redrive(t, x)
		<-n.Done()

		// The state was entered once, before the redrive.
		out, ok := n.Result().Output.(*Object)
		require.True(t, ok)
		require.Equal(t, "2000-01-01T00:00:05.000000+00:00", out.Value("entered"))

		require.Equal(t, `{"Id":"`+n.cfg.ARN+`","Input":{},"Name":"e","RoleArn":"","StartTime":"2000-01-01T00:00:00.000Z",`+
			`"RedriveCount":1,"RedriveTime":"2000-01-01T00:01:05.000Z"}`, Compact(n.open().ctx.Value("Execution")))
	})
}

// The cause of a failure names the event its state was entered at, which the
// events a redrive adds do not change.
func Test_redriveCauseNamesTheState(t *testing.T) {
	for name, definition := range map[string]string{
		"JSONPath Wait": `{"StartAt":"S","States":{"S":{"Type":"Wait","SecondsPath":"$.none","End":true}}}`,
		"JSONPath Task": `{"StartAt":"S","States":{"S":{"Type":"Task","Resource":"arn:aws:states:::test:call",
			"TimeoutSecondsPath":"$.none","End":true}}}`,
		"JSONata Pass": `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Pass","Output":"{% $none %}",
			"End":true}}}`,
		"JSONata Map": `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Map","Items":[1],
			"ItemSelector":"{% $none %}","ItemProcessor":{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}},
			"End":true}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := startRedrivable(t, definition, `{}`, newWorkHost())
				n := redrive(t, x)
				<-n.Done()

				require.Contains(t, *x.Result().Cause, "'S' (entered at the event id #2)")
				require.Equal(t, *x.Result().Cause, *n.Result().Cause)
			})
		})
	}
}

// The retries of the state start afresh, and one that fails for good is a
// failure like any other: the Catch takes it.
func Test_redriveRetriesAfresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		h.answer = func(n int, _ *Object) (any, *Failure) {
			if n <= 5 {
				return nil, &Failure{Event: evTaskFailed, Name: new(errE)}
			}

			return nil, nil
		}

		x := startRedrivable(t, `{"StartAt":"S","States":{"S":{"Type":"Task","Resource":"arn:aws:states:::test:call",
			"Parameters":{"retries.$":"$$.State.RetryCount"},"End":true,
			"Retry":[{"ErrorEquals":["E"],"IntervalSeconds":1,"MaxAttempts":2}]}}}`, `{}`, h)
		<-x.Done()
		require.Equal(t, 3, h.called())

		n := redrive(t, x)
		<-n.Done()
		require.Equal(t, 6, h.called())
		require.Equal(t, `{"retries":2}`, Compact(n.Result().Output))
	})
}

// A Parallel that fails again after a redrive tries again as a whole, and the
// attempt after that is what the next redrive goes on with.
func Test_redriveThenRetryWhole(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		h.answer = func(n int, params *Object) (any, *Failure) {
			if _, fails := params.Get("fails"); fails && n <= 8 {
				return nil, &Failure{Event: evTaskFailed, Name: new(errE)}
			}

			return nil, nil
		}

		x := startRedrivable(t, `{"StartAt":"S","States":{"S":{"Type":"Parallel","End":true,
			"Retry":[{"ErrorEquals":["E"],"IntervalSeconds":1,"MaxAttempts":1}],"Branches":[
			{"StartAt":"A","States":{"A":{"Type":"Task","Resource":"arn:aws:states:::test:call",
				"Parameters":{"id":"A"},"End":true}}},
			{"StartAt":"B","States":{"B":{"Type":"Task","Resource":"arn:aws:states:::test:call",
				"Parameters":{"fails":1,"s":1},"End":true}}}]}}}`, `{}`, h)
		<-x.Done()
		require.Equal(t, 4, h.called(), "two attempts of two branches")

		n := redrive(t, x)
		<-n.Done()
		require.Equal(t, 7, h.called(), "B alone, then an attempt of both")
		require.Equal(t, StatusFailed, n.Result().Status)

		n = redrive(t, n)
		<-n.Done()
		require.Equal(t, StatusSucceeded, n.Result().Status, "B alone failed, then both ran")
		require.Equal(t, 10, h.called())
	})
}

// A task token of the run before the redrive reaches nothing, nor does a timer
// or an answer of it.
func Test_redriveLeavesTheOldTaskBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		x := startRedrivable(t, `{"StartAt":"S","States":{"S":{"Type":"Task",
			"Resource":"arn:aws:states:::test:call.waitForTaskToken","Parameters":{"token.$":"$$.Task.Token"},
			"TimeoutSeconds":100,"HeartbeatSeconds":60,"End":true}}}`, `{}`, h)
		synctest.Wait()
		time.Sleep(50 * time.Second)
		require.True(t, x.Stop(nil, nil, time.Now()))

		n := redrive(t, x)
		synctest.Wait()
		require.Len(t, h.tokens, 2)

		history := chainFrom(n, 1)

		require.False(t, h.tokens[0].Succeed(`1`))
		require.False(t, h.tokens[0].Heartbeat())
		h.tokens[0].Fail(nil, nil)

		// Past the timeout of the first attempt, and not the second's.
		time.Sleep(55 * time.Second)
		synctest.Wait()
		require.Equal(t, history, chainFrom(n, 1))

		require.True(t, h.tokens[1].Succeed(`2`))
		<-n.Done()
		require.Equal(t, `2`, Compact(n.Result().Output))
	})
}

// The responses of a mocked test case go on where they stopped.
func Test_redriveMocks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := redrivable(t, `{"StartAt":"S","States":{"S":{"Type":"Task","Resource":"arn:aws:states:::test:call",
			"End":true}}}`, `{}`, newWorkHost())
		cfg.Mock = NewMockCase(map[string][]MockResponse{"S": {
			{Throw: true, Error: "first", Calls: 1}, {Throw: true, Error: "second", Calls: 1}, {Return: int64(3), Calls: 1},
		}})

		x := Start(cfg)
		<-x.Done()
		require.Equal(t, "first", *x.Result().Error)

		x = redrive(t, x)
		<-x.Done()
		require.Equal(t, "second", *x.Result().Error)

		x = redrive(t, x)
		<-x.Done()
		require.Equal(t, `3`, Compact(x.Result().Output))
	})
}

// An execution that ended in a distributed Map, wherever that is, is not
// redriven. One that has left it, or not entered it, is.
func Test_redriveDistributedMap(t *testing.T) {
	const (
		distributed = `{"StartAt":"D","States":{"D":{"Type":"Map","ItemsPath":"$.items","ItemProcessor":{
			"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"T","States":{
			"T":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"s":1},"End":true}}},"End":true}}}`
		fails = `{"StartAt":"F","States":{"F":{"Type":"Wait","Seconds":2,"Next":"T"},"T":{"Type":"Task",
			"Resource":"arn:aws:states:::test:call","Parameters":{"fails":1},"End":true}}}`
	)

	parallel := func(branches ...string) string {
		return `{"StartAt":"S","States":{"S":{"Type":"Parallel","End":true,"Branches":[` +
			strings.Join(branches, ",") + `]}}}`
	}

	for name, tt := range map[string]struct {
		definition string
		stop       time.Duration
		refused    bool
	}{
		"the state":                 {definition: distributed, stop: time.Second / 2, refused: true},
		"in a branch":               {definition: parallel(fails, distributed), stop: time.Second / 2, refused: true},
		"in a branch of a branch":   {definition: parallel(parallel(distributed)), stop: time.Second / 2, refused: true},
		"in a branch that has left": {definition: parallel(fails, distributed)},
		"after the state it ended in": {definition: strings.Replace(distributed, `{"StartAt":"D","States":{`,
			`{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":1,"Next":"D"},`, 1), stop: time.Second / 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newWorkHost()
				failed := false
				h.answer = func(_ int, params *Object) (any, *Failure) {
					if _, last := params.Get("fails"); last && !failed {
						failed = true

						return nil, &Failure{Event: evTaskFailed, Name: new(errE)}
					}

					return nil, nil
				}

				x := startRedrivable(t, tt.definition, `{"items":[1,2]}`, h)
				if tt.stop > 0 {
					time.Sleep(tt.stop)
					synctest.Wait()
					require.True(t, x.Stop(nil, nil, time.Now()))
				}

				<-x.Done()

				n, err := x.Redrive(time.Now())
				if tt.refused {
					require.ErrorIs(t, err, ErrDistributedMap)

					return
				}

				require.NoError(t, err)
				<-n.Done()
				require.Equal(t, StatusSucceeded, n.Result().Status)
				require.Len(t, n.MapRuns(), 1)
			})
		})
	}
}

// Only a run that ended short of its program, and can be redriven, keeps
// anything of its frames, and a redrive takes it.
func Test_redriveKeepsWhatItNeeds(t *testing.T) {
	const (
		fail  = `{"StartAt":"S","States":{"S":{"Type":"Fail"}}}`
		pass  = `{"StartAt":"S","States":{"S":{"Type":"Pass","End":true}}}`
		again = `{"StartAt":"S","States":{"S":{"Type":"Pass","Next":"S"}}}`
	)

	synctest.Test(t, func(t *testing.T) {
		for name, tt := range map[string]struct {
			definition string
			redrivable bool
			kept       bool
		}{
			"that failed":                 {fail, true, true},
			"succeeded":                   {pass, true, false},
			"not to be redriven":          {fail, false, false},
			"ended by its history's size": {again, true, false},
		} {
			cfg := redrivable(t, tt.definition, `{}`, newWorkHost())
			cfg.Redrivable = tt.redrivable

			x := Start(cfg)
			<-x.Done()
			require.Equal(t, tt.kept, x.redrive != nil, name)
			require.Nil(t, x.root, name)

			n, err := x.Redrive(time.Now())
			require.Equal(t, tt.kept, err == nil, name)
			require.True(t, x.redrive == nil || x.redrive.left == nil, name)

			if n != nil {
				<-n.Done()

				_, err = x.Redrive(time.Now())
				require.ErrorIs(t, err, errNothingLeft, "a run is redriven once")
			}
		}
	})
}

// A frame that a finished execution keeps shares its texts with the history.
func Test_redriveSharesTheTexts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := startRedrivable(t, `{"StartAt":"A","States":{"A":{"Type":"Pass","Assign":{"v":[1,2]},"Next":"F"},
			"F":{"Type":"Fail"}}}`, `{}`, newWorkHost())
		<-x.Done()

		require.True(t, x.redrive.left.vars.shared)

		shown := x.History()[2].StateExitedEventDetails.AssignedVariables
		require.Equal(t, reflect.ValueOf(shown).Pointer(), reflect.ValueOf(x.redrive.left.vars.texts).Pointer())
		require.Nil(t, x.redrive.left.vars.values)
		require.Nil(t, x.redrive.left.input)
	})
}

// The last event a history has room for after a redrive is that of its end.
func Test_redriveAtTheHistoryLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Each redrive adds ExecutionRedriven, FailStateEntered and
		// ExecutionFailed to the three events there are.
		x := startRedrivable(t, `{"StartAt":"S","States":{"S":{"Type":"Fail"}}}`, `{}`, newWorkHost())

		for {
			<-x.Done()

			n, err := x.Redrive(time.Now())
			if err != nil {
				break
			}

			x = n
		}

		require.Equal(t, historyLimit-1, x.Result().Events)
	})
}
