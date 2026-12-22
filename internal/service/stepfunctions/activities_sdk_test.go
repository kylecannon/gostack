package stepfunctions_test

import (
	"slices"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// consumer is a machine that takes a task of the activity through aws-sdk and
// answers it with its input.
func consumer(activity string) string {
	return `{"StartAt":"Get","States":{
		"Get":{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:sfn:getActivityTask",
			"Parameters":{"ActivityArn":"` + activity + `"},"Next":"Answer"},
		"Answer":{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:sfn:sendTaskSuccess",
			"Parameters":{"TaskToken.$":"$.TaskToken","Output.$":"$.Input"},"End":true}}}`
}

// An activity's task is taken and answered by another machine through
// aws-sdk:sfn, as LocalStack's activity tests do.
func TestActivityAnsweredThroughSDK(t *testing.T) {
	l := withServices(t, stepfunctions.New(nil))
	arn := str(t, l.ok("CreateActivity", obj{kName: activityWork})[kActivityArn])

	worker := l.start(l.machine("consumer", consumer(arn), nil), `{}`, nil)
	exec := l.start(l.machine("producer", activityTask(arn), nil), `{"in":"v"}`, nil)

	out := l.awaitEndReal(exec)
	require.Equal(t, statusDone, out[kStatus], "%v", out)
	require.JSONEq(t, `{"v":"v"}`, str(t, out[kOutput]))
	require.Equal(t, statusDone, l.awaitEndReal(worker)[kStatus])
}

// Stopping a machine that waits in GetActivityTask ends its poll: the next
// task goes to a poller that is still there.
func TestStopEndsSDKActivityPoll(t *testing.T) {
	l := withServices(t, stepfunctions.New(nil))
	arn := str(t, l.ok("CreateActivity", obj{kName: activityWork})[kActivityArn])

	worker := l.start(l.machine("consumer", consumer(arn), nil), `{}`, nil)
	require.Eventually(t, func() bool {
		return slices.Contains(l.eventTypes(worker), evTaskStarted)
	}, 5*time.Second, 5*time.Millisecond)

	l.ok(opStop, obj{kExecutionArn: worker})
	require.Equal(t, "ABORTED", l.awaitEndReal(worker)[kStatus])

	got := make(chan map[string]any, 1)

	go func() { got <- l.ok(opGetTask, obj{kActivityArn: arn, kWorkerName: "w"}) }()

	l.start(l.machine("producer", activityTask(arn), nil), `{"in":"v"}`, nil)

	select {
	case task := <-got:
		require.NotEmpty(t, task["taskToken"], "the live poller gets the task")
	case <-time.After(10 * time.Second):
		t.Fatal("the task went to the stopped machine's poll")
	}
}
