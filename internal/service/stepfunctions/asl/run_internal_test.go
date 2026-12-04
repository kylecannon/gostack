package asl

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// fakeHost runs timers on the clock of the synctest bubble it is made in, and
// Task states with task.
type fakeHost struct {
	task func(call *TaskCall) (any, *Failure)
}

func (fakeHost) Now() time.Time { return time.Now().UTC() }

func (fakeHost) After(d time.Duration, fn func()) func() {
	t := time.AfterFunc(d, fn)

	return func() { t.Stop() }
}

func (h fakeHost) Task(call *TaskCall) (any, *Failure) { return h.task(call) }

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

	prog, err := ParseProgram(definition)
	require.NoError(t, err)

	return Start(Config{
		Program: prog, Host: fakeHost{task: task}, ARN: "arn:aws:states:us-east-1:000000000000:execution:m:e",
		Name: "e", MachineARN: "arn:aws:states:us-east-1:000000000000:stateMachine:m", MachineName: "m",
		Input: mustJSON(t, input), Start: time.Now(),
	})
}

func eventTypes(x *Execution) []string {
	history := x.History()
	types := make([]string, 0, len(history))

	for _, ev := range history {
		types = append(types, *ev.Type)
	}

	return types
}

const retryTask = `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::x","End":true,
	"Retry":[{"ErrorEquals":["E"],"IntervalSeconds":2,"BackoffRate":3,"MaxAttempts":2}],
	"Catch":[{"ErrorEquals":["States.ALL"],"ResultPath":"$.err","Next":"C"}]},
	"C":{"Type":"Pass","End":true}}}`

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

// A fault in the interpreter fails the execution, and never the goroutine a
// timer runs it on.
func Test_panicFailsTheExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const task = `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":1,"Next":"T"},
			"T":{"Type":"Task","Resource":"arn:aws:states:::x","End":true}}}`

		x := run(t, task, `{}`, func(*TaskCall) (any, *Failure) { panic("boom") })
		<-x.Done()

		r := x.Result()
		require.Equal(t, StatusFailed, r.Status)
		require.Equal(t, statesRuntime, *r.Error)
		require.Contains(t, *r.Cause, "boom")
	})
}
