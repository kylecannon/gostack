package asl

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// retried calls T until it succeeds, up to 3 retries a second apart.
const retried = `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::test:call",
	"Retry":[{"ErrorEquals":["States.ALL"],"IntervalSeconds":1,"MaxAttempts":3}],"End":true}}}`

// startMocked starts definition with the test case mc, whose host fails any
// call it makes.
func startMocked(t *testing.T, definition string, mc *MockCase) *Execution {
	t.Helper()

	prog, err := ParseProgram(definition)
	require.NoError(t, err)

	host := fakeHost{task: func(*TaskCall) (any, *Failure) {
		t.Error("a mocked state called its service")

		return nil, nil
	}}

	return Start(Config{
		Program: prog, Host: host, ARN: "arn:aws:states:us-east-1:000000000000:execution:m:e",
		Name: "e", MachineARN: "arn:aws:states:us-east-1:000000000000:stateMachine:m", MachineName: "m",
		Input: mustJSON(t, `{}`), Start: time.Now(), Mock: mc,
	})
}

func Test_mocked(t *testing.T) {
	throw := MockResponse{Throw: true, Error: "E", Cause: "c", Calls: 2}

	t.Run("each response answers its calls in turn", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ret := MockResponse{Return: mustJSON(t, `{"v":1}`)}
			x := startMocked(t, retried, NewMockCase(map[string][]MockResponse{"T": {throw, ret}}))
			<-x.Done()

			r := x.Result()
			require.Equal(t, StatusSucceeded, r.Status)
			require.JSONEq(t, `{"v":1}`, Compact(r.Output))
			require.Equal(t, []string{
				"ExecutionStarted", "TaskStateEntered", evTaskScheduled, evTaskStarted, "TaskFailed",
				evTaskScheduled, evTaskStarted, "TaskFailed", evTaskScheduled, evTaskStarted, "TaskSucceeded",
				"TaskStateExited", "ExecutionSucceeded",
			}, eventTypes(x))
		})
	})

	// Calls 2 and 3 have no response: each fails the task with States.Runtime,
	// which States.ALL retries until the retries run out.
	t.Run("a call past the last response fails the task", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			x := startMocked(t, retried, NewMockCase(map[string][]MockResponse{"T": {throw}}))
			<-x.Done()

			r := x.Result()
			require.Equal(t, StatusFailed, r.Status)
			require.Contains(t, *r.Cause, "No Local mocked response definition for state 'T' and invocation number '3'",
				"%v", eventTypes(x))
		})
	})
}
