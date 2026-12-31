package asl

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/stretchr/testify/require"
)

// TaskCall is the call of a Task state whose resource is
// arn:aws:states:::test:call, which fakeHost runs with its task.
type TaskCall = ServiceCall

// TestMain adds the test integration, which takes any parameters.
func TestMain(m *testing.M) {
	serviceTasks["test"] = &serviceTask{actions: map[string]*serviceAction{"call": {}}, callbacks: true}

	m.Run()
}

// fakeHost runs timers on the clock of the synctest bubble it is made in, and
// Task states with task.
type fakeHost struct {
	task func(call *TaskCall) (any, *Failure)
	s3   func(action string, parameters any) (any, error)
}

func (h fakeHost) Call(_ context.Context, call *ServiceCall) (any, error) {
	out, fl := h.task(call)
	if fl != nil {
		return nil, fl
	}

	return out, nil
}

func (fakeHost) Normalize(_ *ServiceCall, out any) any { return out }

func (fakeHost) Register(*Callback) func() { return func() {} }

func (fakeHost) Schedule(*ActivityTask) (func(), bool) { return nil, false }

func (fakeHost) Now() time.Time { return time.Now().UTC() }

func (fakeHost) After(d time.Duration, fn func()) func() {
	t := time.AfterFunc(d, fn)

	return func() { t.Stop() }
}

func (h fakeHost) S3(action string, parameters any) (any, error) {
	if h.s3 == nil {
		return nil, typeError("no S3 here")
	}

	return h.s3(action, parameters)
}

// failing is a Task that fails with errName its first n calls, then returns
// its parameters.
func failing(n int, errName string) func(*TaskCall) (any, *Failure) {
	calls := 0

	return func(call *TaskCall) (any, *Failure) {
		calls++
		if calls <= n {
			return nil, &Failure{Event: evTaskFailed, Name: new(errName), Cause: new("attempt failed")}
		}

		return call.Parameters, nil
	}
}

func run(t *testing.T, definition, input string, task func(*TaskCall) (any, *Failure)) *Execution {
	t.Helper()

	return startOn(t, definition, input, fakeHost{task: task})
}

// startOn starts definition with input on host as execution e of machine m.
func startOn(t *testing.T, definition, input string, host Host) *Execution {
	t.Helper()

	prog, err := ParseProgram(definition)
	require.NoError(t, err)

	return Start(Config{
		Program: prog, Host: host, ARN: testExecution,
		Name: "e", MachineARN: testMachine, MachineName: "m",
		Input: mustJSON(t, input), Start: time.Now(),
	})
}

const (
	testMachine   = "arn:aws:states:us-east-1:000000000000:stateMachine:m"
	testExecution = "arn:aws:states:us-east-1:000000000000:execution:m:e"
)

// History is every event recorded so far.
func (x *Execution) History() []*sfnapi.HistoryEvent {
	events, _, _ := x.Events(HistoryPage{})

	return events
}

func eventTypes(x *Execution) []string {
	history := x.History()
	types := make([]string, 0, len(history))

	for _, ev := range history {
		types = append(types, *ev.Type)
	}

	return types
}

const retryTask = `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true,
	"Parameters":{"a.$":"$.a"},
	"Retry":[{"ErrorEquals":["E"],"IntervalSeconds":2,"BackoffRate":3,"MaxAttempts":2}],
	"Catch":[{"ErrorEquals":["States.ALL"],"ResultPath":"$.err","Next":"C"}]},
	"C":{"Type":"Pass","End":true}}}`

func Test_assignedVariables(t *testing.T) {
	x := run(t, `{"StartAt":"P","States":{"P":{"Type":"Pass",
		"Assign":{"s":"{\"k\":\"v\"}","n":2,"o":{"a":[1]}},"End":true}}}`, `{}`, nil)
	<-x.Done()

	require.Equal(t, map[string]string{"s": `"{\"k\":\"v\"}"`, "n": "2", "o": `{"a":[1]}`},
		x.History()[2].StateExitedEventDetails.AssignedVariables)
}

func Test_choiceComparesVariables(t *testing.T) {
	x := run(t, `{"StartAt":"S","States":{"S":{"Type":"Pass","Assign":{"g":"a","w":"b"},"Next":"C"},
		"C":{"Type":"Choice","Choices":[{"Variable":"$g","StringEqualsPath":"$w","Next":"Y"}],"Default":"N"},
		"N":{"Type":"Pass","Assign":{"g.$":"$w"},"Next":"C"},"Y":{"Type":"Pass","Result":"ok","End":true}}}`, `{}`, nil)
	<-x.Done()

	r := x.Result()
	require.Equal(t, StatusSucceeded, r.Status)
	require.Equal(t, `"ok"`, Compact(r.Output))
}

func Test_retryAndCatch(t *testing.T) {
	cases := []struct {
		name     string
		failures int
		status   string
		output   string
		// elapsed is the fake time the retries waited: 2s, then 2s*3.
		elapsed time.Duration
	}{
		{"first attempt", 0, StatusSucceeded, aOne, 0},
		{"one retry", 1, StatusSucceeded, aOne, 2 * time.Second},
		{"two retries", 2, StatusSucceeded, aOne, 8 * time.Second},
		{"caught", 3, StatusSucceeded, `{"a":1,"err":{"Error":"E","Cause":"attempt failed"}}`, 8 * time.Second},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				x := run(t, retryTask, aOne, failing(c.failures, "E"))
				<-x.Done()

				r := x.Result()
				require.Equal(t, c.status, r.Status)
				require.Equal(t, c.output, Compact(r.Output))
				require.Equal(t, c.elapsed, time.Since(start))
			})
		})
	}
}

func Test_stopWakesWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const wait = `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":3600,"End":true}}}`

		x := run(t, wait, `{}`, nil)
		synctest.Wait()

		require.True(t, x.Stop(new("Err"), new("why"), time.Now()))
		<-x.Done()

		r := x.Result()
		require.Equal(t, StatusAborted, r.Status)
		require.Equal(t, "Err", *r.Error)
		require.Equal(t, []string{"ExecutionStarted", "WaitStateEntered", "ExecutionAborted"}, eventTypes(x))
		require.False(t, x.Stop(nil, nil, time.Now()), "a stopped execution stops once")
	})
}

// A Parallel state that a stop or the machine's timeout cuts short has not
// succeeded, though some of its branches have.
func Test_haltedParallelDoesNotSucceed(t *testing.T) {
	const parallel = `{"TimeoutSeconds":60,"StartAt":"S","States":{"S":{"Type":"Parallel","End":true,"Branches":[
		{"StartAt":"A","States":{"A":{"Type":"Pass","End":true}}},
		{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":3600,"End":true}}}]}}}`

	for ended, halt := range map[string]func(*Execution){
		"Aborted":  func(x *Execution) { x.Stop(nil, nil, time.Now()) },
		"TimedOut": func(*Execution) {},
	} {
		t.Run(ended, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := run(t, parallel, `{}`, nil)
				synctest.Wait()
				halt(x)
				<-x.Done()

				require.Equal(t, "ExecutionStarted ParallelStateEntered ParallelStateStarted PassStateEntered PassStateExited "+
					"WaitStateEntered Execution"+ended, strings.Join(eventTypes(x), " "))
			})
		})
	}
}

func Test_timeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const slow = `{"TimeoutSeconds":5,"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":60,"End":true}}}`

		start := time.Now()
		x := run(t, slow, `{}`, nil)
		<-x.Done()

		require.Equal(t, StatusTimedOut, x.Result().Status)
		require.Equal(t, 5*time.Second, time.Since(start))
		require.Equal(t, "ExecutionTimedOut", eventTypes(x)[len(eventTypes(x))-1])
	})
}

// The error name of a failed expression is a custom name like any other in a
// machine without JSONata: one that States raises, so a Parallel or a Map
// refuses to hand it on.
func Test_queryErrorNameInJSONPath(t *testing.T) {
	const (
		notArray = `{"StartAt":"M","States":{"M":{"Type":"Map","End":true,"ItemProcessor":{"StartAt":"I","States":{
			"I":{"Type":"Pass","End":true}}}}}}`
		failState = `{"StartAt":"F","States":{"F":{"Type":"Fail","Error":"States.QueryEvaluationError","Cause":"why"}}}`
	)

	parallel := func(branch string) string {
		return `{"StartAt":"S","States":{"S":{"Type":"Parallel","End":true,"Branches":[` + branch + `]}}}`
	}

	iterated := func(processor string) string {
		return `{"StartAt":"S","States":{"S":{"Type":"Map","ItemsPath":"$.items","End":true,"ItemProcessor":` +
			processor + `}}}`
	}

	for name, definition := range map[string]string{
		"a Map in a branch whose input is no array": parallel(notArray),
		"a Map in a Map whose input is no array":    iterated(notArray),
		"a Fail state in a branch":                  parallel(failState),
		"a Fail state in a Map":                     iterated(failState),
	} {
		t.Run(name, func(t *testing.T) {
			x := run(t, definition, `{"items":[{}]}`, nil)
			<-x.Done()

			r := x.Result()
			require.Equal(t, statesRuntime, *r.Error)
			require.Contains(t, *r.Cause,
				"Custom Error Names MUST NOT begin with the prefix 'States.', got 'States.QueryEvaluationError'.")
		})
	}
}

// A state of a type there is none of ends the execution in both languages.
func Test_unknownStateType(t *testing.T) {
	for _, language := range []string{JSONPath, JSONata} {
		t.Run(language, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := run(t, `{"StartAt":"S","States":{"S":{"Type":"Nope","QueryLanguage":"`+language+`","End":true}}}`, `{}`, nil)
				requireFailure(t, x, statesRuntime, "ValueError(Unknown state type 'Nope'.)")
			})
		})
	}
}

// Finished executions are kept for DescribeExecution, without what only a
// running one needs.
func Test_endDropsTheFrames(t *testing.T) {
	const waiting = `{"QueryLanguage":"JSONata","StartAt":"A","States":{
		"A":{"Type":"Pass","Assign":{"v":"{% $states.input %}"},"Output":"{% $states.context.Execution.Input %}","Next":"W"},
		"W":{"Type":"Wait","Seconds":60,"Output":"{% $v %}","End":true}}}`

	synctest.Test(t, func(t *testing.T) {
		done := run(t, waiting, `{"a":1}`, nil)
		<-done.Done()
		require.Equal(t, `{"a":1}`, Compact(done.Result().Output))

		stopped := run(t, waiting, `{"a":1}`, nil)
		synctest.Wait()
		require.True(t, stopped.Stop(nil, nil, time.Now()))

		for _, x := range []*Execution{done, stopped} {
			require.Nil(t, x.root)
			require.Empty(t, x.queries.constant)
		}
	})
}

// A State is read at every step of every execution: 768 bytes is a size class
// of the allocator, and the next one is 896.
func Test_stateSize(t *testing.T) {
	require.LessOrEqual(t, unsafe.Sizeof(State{}), uintptr(768))
}

// A fault in the interpreter fails the execution, and never the goroutine a
// timer runs it on.
func Test_panicFailsTheExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const task = `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":1,"Next":"T"},
			"T":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true}}}`

		x := run(t, task, `{}`, func(*TaskCall) (any, *Failure) { panic("boom") })
		<-x.Done()

		r := x.Result()
		require.Equal(t, StatusFailed, r.Status)
		require.Equal(t, statesRuntime, *r.Error)
		require.Contains(t, *r.Cause, "boom")
	})
}

// An execution, a frame and a map run fill allocation size classes, and in the
// next ones 16 small executions side by side took 8% longer. What few of them
// have goes behind redriveState or progress.
func Test_sizeClasses(t *testing.T) {
	require.LessOrEqual(t, unsafe.Sizeof(Execution{}), uintptr(512))
	require.LessOrEqual(t, unsafe.Sizeof(frame{}), uintptr(208))
	require.LessOrEqual(t, unsafe.Sizeof(mapRun{}), uintptr(256))
	require.LessOrEqual(t, unsafe.Sizeof(part{}), uintptr(40), "an inline Map has one for each item")
}
