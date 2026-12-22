package asl

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func Test_parseResource(t *testing.T) {
	t.Parallel()

	cases := []struct {
		arn                                 string
		kind                                resourceKind
		service, action, condition, api, ev string
	}{
		{
			arn: "arn:aws:states:::aws-sdk:s3:getObject", kind: resourceService,
			service: "aws-sdk:s3", action: "getObject", api: "s3", ev: "getObject",
		},
		{
			arn: "arn:aws:states:::aws-sdk:sfn:sendTaskSuccess.waitForTaskToken", kind: resourceService,
			service: "aws-sdk:sfn", action: "sendTaskSuccess", condition: "waitForTaskToken", api: "sfn",
			ev: "sendTaskSuccess.waitForTaskToken",
		},
		{
			arn: "arn:aws:states:::states:startExecution.sync:2", kind: resourceService,
			service: statesService, action: "startExecution", condition: sync2Pattern, api: statesService,
			ev: "startExecution.sync:2",
		},
		{
			arn: "arn:aws:states:::dynamodb:putItem", kind: resourceService,
			service: dynamodbService, action: "putItem", api: dynamodbService, ev: "putItem",
		},
		// An aws-sdk task never waits for its call to end, and the optimized
		// DynamoDB actions are four.
		{arn: "arn:aws:states:::aws-sdk:sfn:startExecution.sync", service: "aws-sdk:sfn", api: "sfn"},
		{arn: "arn:aws:states:::dynamodb:scan", service: dynamodbService, api: dynamodbService},
		{arn: "arn:aws:states:::aws-sdk:s3", service: awsSDK, api: awsSDK},
		// The integrations gostack has no service for stay unsupported: their
		// tasks fail with States.Runtime naming the resource.
		{arn: "arn:aws:states:::events:putEvents", service: "events", api: "events"},
		{arn: "arn:aws:states:::apigateway:invoke", service: "apigateway", api: "apigateway"},
		{arn: "arn:aws:states:::ecs:runTask.sync", service: "ecs", api: "ecs"},
		{arn: "arn:aws:states:::batch:submitJob.sync", service: "batch", api: "batch"},
		{arn: "arn:aws:states:::glue:startJobRun.sync", service: "glue", api: "glue"},
	}

	for _, c := range cases {
		r := parseResource(c.arn)
		require.Equal(t, c.kind, r.kind, c.arn)
		require.Equal(t, c.service, r.service, c.arn)
		require.Equal(t, c.api, r.api, c.arn)

		if c.kind == resourceService {
			require.Equal(t, c.action, r.action, c.arn)
			require.Equal(t, c.condition, r.condition, c.arn)
			require.Equal(t, c.ev, r.name(), c.arn)
		}
	}
}

const syncTask = `{"StartAt":"T","States":{"T":{"Type":"Task","End":true,
	"Resource":"arn:aws:states:::states:startExecution.sync:2",
	"Parameters":{"StateMachineArn":"arn:aws:states:us-east-1:000000000000:stateMachine:child"}}}}`

// describing answers startExecution, then describeExecution RUNNING for the
// first running polls and status after them, counting the polls.
func describing(running int, status string, polls *atomic.Int32) func(*TaskCall) (any, *Failure) {
	return func(call *TaskCall) (any, *Failure) {
		if call.Action != "describeExecution" {
			return obj("ExecutionArn", "arn:child"), nil
		}

		n := polls.Add(1)
		if int(n) <= running {
			return obj("Status", StatusRunning), nil
		}

		// The host names the members as botocore does: output is the
		// child's, Status the one Normalize would rename.
		return obj("Status", status, "output", `{"r":1}`), nil
	}
}

// A .sync task polls its child every 500 ms while it runs, and ends with its
// description; .sync:2 parses the output.
func Test_syncPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var polls atomic.Int32

		start := time.Now()
		x := run(t, syncTask, `{}`, describing(2, StatusSucceeded, &polls))
		<-x.Done()

		r := x.Result()
		require.Equal(t, StatusSucceeded, r.Status)
		require.Equal(t, int32(3), polls.Load())
		require.Equal(t, time.Second, time.Since(start), "two waits of 500 ms")
		require.JSONEq(t, `{"Status":"SUCCEEDED","output":{"r":1}}`, Compact(r.Output))
	})
}

// A failed child fails the task with States.TaskFailed and the child's
// description as the cause.
func Test_syncChildFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var polls atomic.Int32

		x := run(t, syncTask, `{}`, describing(0, StatusFailed, &polls))
		<-x.Done()

		r := x.Result()
		require.Equal(t, StatusFailed, r.Status)
		require.Equal(t, statesTaskFailed, *r.Error)
		require.JSONEq(t, `{"Status":"FAILED","output":{"r":1}}`, *r.Cause)
	})
}

// Stopping an execution that polls its child ends the polling.
func Test_stopEndsSyncPolls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var polls atomic.Int32

		x := run(t, syncTask, `{}`, describing(1<<30, StatusSucceeded, &polls))
		time.Sleep(2 * time.Second)
		synctest.Wait()

		require.True(t, x.Stop(new("Err"), new("why"), time.Now()))
		<-x.Done()
		require.Equal(t, StatusAborted, x.Result().Status)

		seen := polls.Load()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		require.Equal(t, seen, polls.Load(), "no poll after the stop")
	})
}
