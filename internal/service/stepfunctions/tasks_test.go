package stepfunctions_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/kylecannon/gostack/internal/service/sqs"
	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

const (
	opSendSuccess   = "SendTaskSuccess"
	opSendFailure   = "SendTaskFailure"
	opSendHeartbeat = "SendTaskHeartbeat"
	opGetTask       = "GetActivityTask"
	kTaskToken      = "taskToken"
	kActivityArn    = "activityArn"
	kWorkerName     = "workerName"
	fnARN           = "arn:aws:lambda:us-east-1:000000000000:function:greet"
	queueURL        = "http://sqs.us-east-1.localhost.localstack.cloud:4566/000000000000/out"
	activityPrefix  = "arn:aws:states:us-east-1:000000000000:activity:"
	activityWork    = "work"
	kQueueName      = "QueueName"
	evExecStarted   = "ExecutionStarted"
	evExecSucceeded = "ExecutionSucceeded"
	evTaskScheduled = "TaskScheduled"
	evTaskStarted   = "TaskStarted"
	evTaskEntered   = "TaskStateEntered"
	evTaskExited    = "TaskStateExited"
	evTaskSucceeded = "TaskSucceeded"
	queueName       = "out"
)

// fakeFunction answers a Lambda invocation of a function with its payload:
// the status, the X-Amz-Function-Error and the body.
type fakeFunction func(payload []byte) (int, string, string)

// withTasks serves p with an SQS of its own, and answers Lambda's invoke path
// with functions, by function ARN.
func withTasks(t *testing.T, p *stepfunctions.Provider, functions map[string]fakeFunction) *local {
	t.Helper()

	return &local{t: t, h: tasksHandler(t, p, functions)}
}

// tasksHandler serves p with an SQS of its own, and answers Lambda's invoke
// path with functions, by function ARN, in front of the gateway: the handler
// Task states call through is the one returned.
func tasksHandler(tb testing.TB, p *stepfunctions.Provider, functions map[string]fakeFunction) http.Handler {
	tb.Helper()

	queues := sqs.New(func() sqs.Settings { return sqs.Settings{Host: localHost} },
		func(string) {})
	tb.Cleanup(queues.Close)

	settings := func() gateway.Settings { return gateway.Settings{Listen: []string{gatewayListen}} }
	reg := p.Registration()
	g, err := gateway.New(settings, []service.Registration{reg, logs.New().Registration(), queues.Registration()},
		nil, nil)
	require.NoError(tb, err)

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fn, ok := strings.CutPrefix(r.URL.Path, "/2015-03-31/functions/")
		if !ok {
			g.Handler().ServeHTTP(w, r)

			return
		}

		fn = strings.TrimSuffix(fn, "/invocations")

		body, _ := io.ReadAll(r.Body)

		f, ok := functions[fn]
		if !ok {
			w.Header().Set("X-Amzn-Errortype", "ResourceNotFoundException")
			w.Header().Set("X-Amzn-Requestid", "req-1")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"Type":"User","message":"Function not found: ` + fn + `"}`))

			return
		}

		status, fnErr, out := f(body)
		if fnErr != "" {
			w.Header().Set("X-Amz-Function-Error", fnErr)
		}

		w.Header().Set("X-Amz-Executed-Version", "$LATEST")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(out))
	})
	reg.Bind(h)

	return h
}

// sqsCall sends an SQS json call that must succeed.
func (l *local) sqsCall(op string, body any) map[string]any {
	l.t.Helper()

	payload, err := json.Marshal(body)
	require.NoError(l.t, err)

	req := httptest.NewRequestWithContext(l.t.Context(), http.MethodPost, "/", bytes.NewReader(payload))
	req.Header.Set("Content-Type", amzJSON10)
	req.Header.Set("X-Amz-Target", "AmazonSQS."+op)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/sqs"+
		"/aws4_request, SignedHeaders=host, Signature=x")

	rec := httptest.NewRecorder()
	l.h.ServeHTTP(rec, req)
	require.Equal(l.t, http.StatusOK, rec.Code, "%s: %s", op, rec.Body.String())

	out := map[string]any{}
	require.NoError(l.t, json.Unmarshal(rec.Body.Bytes(), &out))

	return out
}

// receive waits for one message of the queue and returns its body.
func (l *local) receive() string {
	l.t.Helper()

	out := l.sqsCall("ReceiveMessage", obj{"QueueUrl": queueURL, "WaitTimeSeconds": 5})
	msgs := list(l.t, out, "Messages")
	require.Len(l.t, msgs, 1)

	return str(l.t, msgs[0]["Body"])
}

// eventTypes is the type of each event of the execution's history.
func (l *local) eventTypes(arn string) []string {
	l.t.Helper()

	events := list(l.t, l.ok(opHistory, obj{kExecutionArn: arn}), kEvents)
	types := make([]string, len(events))

	for i, ev := range events {
		types[i] = str(l.t, ev["type"])
	}

	return types
}

// details is the member of the first event of the type in the execution's
// history that holds its details.
func (l *local) details(arn, typ, member string) map[string]any {
	l.t.Helper()

	d, ok := l.event(arn, typ)[member].(map[string]any)
	require.True(l.t, ok, "%s has no %s", typ, member)

	return d
}

// event is the first event of the type in the execution's history.
func (l *local) event(arn, typ string) map[string]any {
	l.t.Helper()

	for _, ev := range list(l.t, l.ok(opHistory, obj{kExecutionArn: arn}), kEvents) {
		if ev["type"] == typ {
			return ev
		}
	}

	l.t.Fatalf("no %s event in %v", typ, l.eventTypes(arn))

	return nil
}

// lambdaThenSQS invokes greet with the input and sends what it answered to
// the queue.
const lambdaThenSQS = `{"StartAt":"Invoke","States":{
	"Invoke":{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke",
		"Parameters":{"FunctionName":"` + fnARN + `","Payload.$":"$"},"ResultSelector":{"greeting.$":"$.Payload"},
		"Next":"Send"},
	"Send":{"Type":"Task","Resource":"arn:aws:states:::sqs:sendMessage",
		"Parameters":{"QueueUrl":"` + queueURL + `","MessageBody.$":"$.greeting"},"End":true}}}`

func greet(payload []byte) (int, string, string) {
	var in struct {
		Name string `json:"Name"`
	}
	_ = json.Unmarshal(payload, &in)

	return http.StatusOK, "", `{"hello":"` + in.Name + `"}`
}

func TestLambdaResultReachesSQS(t *testing.T) {
	l := withTasks(t, stepfunctions.New(nil), map[string]fakeFunction{fnARN: greet})
	l.sqsCall("CreateQueue", obj{kQueueName: queueName})

	exec := l.start(l.machine("chain", lambdaThenSQS, nil), `{"Name":"ada"}`, nil)
	out := l.awaitEndReal(exec)
	require.Equal(t, statusDone, out[kStatus], "%v", out)

	var result map[string]any
	require.NoError(t, json.Unmarshal([]byte(str(t, out[kOutput])), &result))
	require.Equal(t, "1b9f210fba4c6b23f79811f4d1c1adff", result["MD5OfMessageBody"], "the MD5 of the body sent")
	require.Contains(t, result, "MessageId")

	// An object body is sent as Python's json.dumps writes it.
	require.Equal(t, `{"hello": "ada"}`, l.receive()) //nolint:testifylint // the spacing is what is checked

	require.Equal(t, []string{
		evExecStarted, evTaskEntered, evTaskScheduled, evTaskStarted, evTaskSucceeded, evTaskExited,
		evTaskEntered, evTaskScheduled, evTaskStarted, evTaskSucceeded, evTaskExited, evExecSucceeded,
	}, l.eventTypes(exec))

	scheduled := l.details(exec, evTaskScheduled, "taskScheduledEventDetails")
	require.Equal(t, "lambda", scheduled["resourceType"])
	require.Equal(t, "invoke", scheduled["resource"])
	require.Equal(t, "us-east-1", scheduled["region"])
	require.Equal(t, `{"FunctionName": "`+fnARN+`", "Payload": {"Name": "ada"}}`, //nolint:testifylint // as above
		scheduled["parameters"])
}

func TestLambdaFailures(t *testing.T) {
	failing := func([]byte) (int, string, string) {
		return http.StatusOK, "Unhandled", `{"errorType":"ValueError","errorMessage":"no"}`
	}
	l := withTasks(t, stepfunctions.New(nil), map[string]fakeFunction{fnARN: failing})

	t.Run("a function error of a bare function ARN is caught by its errorType", func(t *testing.T) {
		const def = `{"StartAt":"F","States":{"F":{"Type":"Task","Resource":"` + fnARN + `","End":true,
			"Catch":[{"ErrorEquals":["ValueError"],"Next":"C"}]},"C":{"Type":"Pass","End":true}}}`

		exec := l.start(l.machine("bare", def, nil), `{}`, nil)
		out := l.awaitEndReal(exec)
		require.Equal(t, statusDone, out[kStatus], "%v", out)
		require.JSONEq(t, `{"Error":"ValueError","Cause":"{\"errorType\":\"ValueError\",\"errorMessage\":\"no\"}"}`,
			str(t, out[kOutput]))
		require.Contains(t, l.eventTypes(exec), "LambdaFunctionFailed")
	})

	t.Run("a function that is not there fails lambda:invoke with Lambda.ResourceNotFoundException", func(t *testing.T) {
		const def = `{"StartAt":"F","States":{"F":{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke",
			"Parameters":{"FunctionName":"none"},"End":true}}}`

		exec := l.start(l.machine("none", def, nil), `{}`, nil)
		out := l.awaitEndReal(exec)
		require.Equal(t, statusFailed, out[kStatus], "%v", out)
		require.Equal(t, "Lambda.ResourceNotFoundException", out[kError])
		require.Equal(t, "Function not found: none (Service: AWSLambda; Status Code: 404; "+
			"Error Code: ResourceNotFoundException; Request ID: req-1; Proxy: null)", out[kCause])
	})
}

// callback sends the task token to the queue and waits for it, with a
// heartbeat of 2 seconds.
const callback = `{"StartAt":"Wait","States":{"Wait":{"Type":"Task",
	"Resource":"arn:aws:states:::sqs:sendMessage.waitForTaskToken","HeartbeatSeconds":2,
	"Parameters":{"QueueUrl":"` + queueURL + `","MessageBody":{"token.$":"$$.Task.Token"}},"End":true,
	"Catch":[{"ErrorEquals":["States.ALL"],"Next":"Caught"}]},"Caught":{"Type":"Pass","End":true}}}`

// token receives the message callback sent and returns its task token.
func (l *local) token() string {
	l.t.Helper()

	var body struct {
		Token string `json:"token"`
	}
	require.NoError(l.t, json.Unmarshal([]byte(l.receive()), &body))
	require.NotEmpty(l.t, body.Token)

	return body.Token
}

func TestWaitForTaskToken(t *testing.T) {
	l := withTasks(t, stepfunctions.New(nil), nil)
	l.sqsCall("CreateQueue", obj{kQueueName: queueName})
	machine := l.machine("callback", callback, nil)

	t.Run("SendTaskSuccess resumes the task with its output", func(t *testing.T) {
		exec := l.start(machine, `{}`, nil)
		token := l.token()

		l.ok(opSendHeartbeat, obj{kTaskToken: token})
		l.ok(opSendSuccess, obj{kTaskToken: token, kOutput: doneAnswer})

		out := l.awaitEndReal(exec)
		require.Equal(t, statusDone, out[kStatus], "%v", out)
		require.JSONEq(t, doneAnswer, str(t, out[kOutput]))
		require.Equal(t, []string{
			evExecStarted, evTaskEntered, evTaskScheduled, evTaskStarted, "TaskSubmitted", evTaskSucceeded,
			evTaskExited, evExecSucceeded,
		}, l.eventTypes(exec))
		require.InDelta(t, 2, l.details(exec, evTaskScheduled, "taskScheduledEventDetails")["heartbeatInSeconds"], 0)
	})

	t.Run("SendTaskFailure fails the task, null error and cause staying null", func(t *testing.T) {
		exec := l.start(machine, `{}`, nil)
		l.ok(opSendFailure, obj{kTaskToken: l.token()})

		out := l.awaitEndReal(exec)
		require.Equal(t, statusDone, out[kStatus], "%v", out)
		require.JSONEq(t, `{"Error":null,"Cause":null}`, str(t, out[kOutput]))
	})

	t.Run("no heartbeat in time times the task out", func(t *testing.T) {
		exec := l.start(machine, `{}`, nil)
		token := l.token()

		out := l.awaitEndReal(exec)
		require.Equal(t, statusDone, out[kStatus], "%v", out)
		require.JSONEq(t, `{"Error":"States.Timeout","Cause":""}`, str(t, out[kOutput]))
		require.Contains(t, l.eventTypes(exec), "TaskTimedOut")

		l.fail(opSendHeartbeat, obj{kTaskToken: token}, "InvalidToken", "")
		l.fail(opSendSuccess, obj{kTaskToken: token, kOutput: `{}`}, "InvalidToken", "Invalid token")
	})

	t.Run("a token no task gave is refused", func(*testing.T) {
		const unknown = "unknown"

		l.fail(opSendSuccess, obj{kTaskToken: unknown, kOutput: `{}`}, "InvalidToken", "Invalid token")
		l.fail(opSendFailure, obj{kTaskToken: unknown}, "InvalidToken", "Invalid token")
		l.fail(opSendHeartbeat, obj{kTaskToken: unknown}, "InvalidToken", "")
	})
}

// activityTask runs the activity a, with the input under "in".
func activityTask(a string) string {
	return `{"StartAt":"A","States":{"A":{"Type":"Task","Resource":"` + a + `",
		"Parameters":{"v.$":"$.in"},"End":true}}}`
}

func TestActivityTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		created := l.ok("CreateActivity", obj{kName: activityWork})
		arn := str(t, created[kActivityArn])
		require.Equal(t, activityPrefix+"work", arn)
		require.Equal(t, arn, str(t, l.ok("CreateActivity", obj{kName: activityWork})[kActivityArn]), "create is idempotent")

		machine := l.machine("act", activityTask(arn), nil)

		// A poller waiting before the task is scheduled gets it.
		got := make(chan map[string]any)

		go func() { got <- l.ok(opGetTask, obj{kActivityArn: arn, kWorkerName: "w1"}) }()

		synctest.Wait()

		exec := l.start(machine, `{"in":7}`, nil)
		task := <-got
		require.Equal(t, `{"v": 7}`, task[kInput])

		l.ok(opSendSuccess, obj{kTaskToken: task[kTaskToken], kOutput: taskAnswer})

		out := l.awaitEnd(exec)
		require.Equal(t, statusDone, out[kStatus], "%v", out)
		require.JSONEq(t, taskAnswer, str(t, out[kOutput]))
		require.Equal(t, []string{
			evExecStarted, evTaskEntered, "ActivityScheduled", "ActivityStarted", "ActivitySucceeded",
			evTaskExited, evExecSucceeded,
		}, l.eventTypes(exec))
		require.Equal(t, "w1", l.details(exec, "ActivityStarted", "activityStartedEventDetails")[kWorkerName])

		// With no task, GetActivityTask answers empty after a minute.
		start := time.Now()
		require.Empty(t, l.ok(opGetTask, obj{kActivityArn: arn}))
		require.Equal(t, time.Minute, time.Since(start))
	})
}

// TestTokenAfterTheRun: SendTaskFailure takes the token of a STANDARD execution
// that has ended, as LocalStack does, and the State lists no tokens to forget
// with it.
func TestTokenAfterTheRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := stepfunctions.New(nil)
		l := &local{t: t, h: handlerFor(t, p, nil)}
		l.ok("CreateActivity", obj{kName: activityWork})

		exec := l.start(l.machine("act", activityTask(activityPrefix+activityWork), nil), `{"in":7}`, nil)
		task := l.ok(opGetTask, obj{kActivityArn: activityPrefix + activityWork})
		l.ok(opSendSuccess, obj{kTaskToken: task[kTaskToken], kOutput: taskAnswer})
		require.Equal(t, statusDone, l.awaitEnd(exec)[kStatus])

		tokens, executions := stepfunctions.RegisteredTokens(p, "000000000000", "us-east-1")
		require.Equal(t, 1, tokens)
		require.Zero(t, executions)

		l.fail(opSendSuccess, obj{kTaskToken: task[kTaskToken], kOutput: taskAnswer}, codeInvalidToken, "")
		l.ok(opSendFailure, obj{kTaskToken: task[kTaskToken]})
		l.fail(opSendFailure, obj{kTaskToken: "never"}, codeInvalidToken, "")
	})
}

func TestActivityTaskOfMissingActivity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		exec := l.start(l.machine("act", activityTask(activityPrefix+"none"), nil), `{"in":1}`, nil)

		out := l.awaitEnd(exec)
		require.Equal(t, statusFailed, out[kStatus], "%v", out)
		require.Equal(t, "States.Runtime", out[kError])
		require.Contains(t, str(t, out[kCause]), "The activity activity_arn does not exist.")
	})
}

func TestActivityAPI(t *testing.T) {
	l := newLocal(t)

	for _, name := range []string{"b", "a"} {
		l.ok("CreateActivity", obj{kName: name})
	}

	require.Equal(t, []any{"b", "a"}, field(list(t, l.ok("ListActivities", obj{}), "activities"), kName),
		"in the order they were created")

	d := l.ok("DescribeActivity", obj{kActivityArn: activityPrefix + "a"})
	require.Equal(t, "a", d[kName])
	require.Equal(t, map[string]any{kType: "AWS_OWNED_KEY"}, d["encryptionConfiguration"])

	l.ok("DeleteActivity", obj{kActivityArn: activityPrefix + "a"})
	l.ok("DeleteActivity", obj{kActivityArn: activityPrefix + "a"})
	l.fail("DescribeActivity", obj{kActivityArn: activityPrefix + "a"}, "ActivityDoesNotExist",
		"Activity Does Not Exist: '"+activityPrefix+"a'")
	l.fail(opGetTask, obj{kActivityArn: activityPrefix + "a"}, "ActivityDoesNotExist", "")
	l.fail("CreateActivity", obj{kName: "a b"}, "InvalidName", "Invalid Name: 'a b'")
	l.fail("DescribeActivity", obj{kActivityArn: "no_an_activity_arn"}, "InvalidArn",
		"Invalid Arn: 'Invalid ARN prefix: no_an_activity_arn'")
}

// A poller whose caller is gone takes no task, so the next poller gets it.
func TestActivityTaskForGoneCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		arn := str(t, l.ok("CreateActivity", obj{kName: activityWork})[kActivityArn])
		l.start(l.machine("act", activityTask(arn), nil), `{"in":3}`, nil)
		synctest.Wait()

		gone, cancel := context.WithCancel(t.Context())
		cancel()
		l.callContext(gone, targetSFN, opGetTask, obj{kActivityArn: arn})

		start := time.Now()
		task := l.ok(opGetTask, obj{kActivityArn: arn})
		require.Equal(t, `{"v": 3}`, task[kInput], "the task stayed queued")
		require.Zero(t, time.Since(start))
	})
}

// A DeleteActivity releases the pollers waiting on it with no task.
func TestDeleteActivityDuringPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		arn := str(t, l.ok("CreateActivity", obj{kName: activityWork})[kActivityArn])

		done := make(chan map[string]any)

		go func() { done <- l.ok(opGetTask, obj{kActivityArn: arn}) }()

		synctest.Wait()

		start := time.Now()

		l.ok("DeleteActivity", obj{kActivityArn: arn})
		require.Empty(t, <-done)
		require.Zero(t, time.Since(start))
	})
}

// A Restore releases the pollers of the activities it replaces: one whose
// activity the snapshot lacks answers empty at once, and one whose activity
// it holds waits on the restored activity and gets its next task.
func TestRestoreReleasesActivityPollers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := stepfunctions.New(nil)
		l := &local{t: t, h: handlerFor(t, p, nil)}
		kept := str(t, l.ok("CreateActivity", obj{kName: activityWork})[kActivityArn])

		var saved bytes.Buffer
		require.NoError(t, p.Snapshot(&saved))

		gone := str(t, l.ok("CreateActivity", obj{kName: "dropped"})[kActivityArn])

		goneDone, keptDone := make(chan map[string]any), make(chan map[string]any)

		go func() { goneDone <- l.ok(opGetTask, obj{kActivityArn: gone}) }()
		go func() { keptDone <- l.ok(opGetTask, obj{kActivityArn: kept}) }()

		synctest.Wait()

		start := time.Now()

		require.NoError(t, p.Restore(bytes.NewReader(saved.Bytes())))
		require.Empty(t, <-goneDone)
		require.Zero(t, time.Since(start))

		// The kept poller wakes with the others: it returns empty when it looks
		// before the snapshot's activities are back, else it waits for the task.
		// Either way the task reaches a poller at once.
		l.start(l.machine("act", activityTask(kept), nil), `{"in":5}`, nil)

		got := <-keptDone
		if len(got) == 0 {
			got = l.ok(opGetTask, obj{kActivityArn: kept})
		}

		require.Equal(t, `{"v": 5}`, got[kInput])
		require.Zero(t, time.Since(start))
	})
}

// A Shutdown releases the pollers waiting for a task at once.
func TestShutdownReleasesActivityPollers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := stepfunctions.New(nil)
		l := &local{t: t, h: handlerFor(t, p, nil)}
		arn := str(t, l.ok("CreateActivity", obj{kName: activityWork})[kActivityArn])

		done := make(chan map[string]any)

		go func() { done <- l.ok(opGetTask, obj{kActivityArn: arn}) }()

		synctest.Wait()

		start := time.Now()

		p.Shutdown()
		require.Empty(t, <-done)
		require.Zero(t, time.Since(start))
	})
}

// A stop that races a poller's answer ends the execution one way, and either
// way the answer returns.
func TestStopRacesTaskSuccess(t *testing.T) {
	for range 20 {
		synctest.Test(t, func(t *testing.T) {
			l := newLocal(t)
			arn := str(t, l.ok("CreateActivity", obj{kName: activityWork})[kActivityArn])
			exec := l.start(l.machine("act", activityTask(arn), nil), `{"in":1}`, nil)
			task := l.ok(opGetTask, obj{kActivityArn: arn})

			var wg sync.WaitGroup

			wg.Go(func() { l.call(targetSFN, opSendSuccess, obj{kTaskToken: task[kTaskToken], kOutput: `{}`}) })
			wg.Go(func() { l.call(targetSFN, opStop, obj{kExecutionArn: exec}) })
			wg.Wait()

			out := l.awaitEnd(exec)
			require.Contains(t, []any{statusDone, "ABORTED"}, out[kStatus])
		})
	}
}

// mockConfig mocks the Lambda call of lambdaThenSQS for test case "tc", once
// failing and then answering, and its SQS call.
const mockConfig = `{
  "StateMachines": {"chain": {"TestCases": {"tc": {"Invoke": "flaky", "Send": "sent"}}}},
  "MockedResponses": {
    "flaky": {"0": {"Throw": {"Error": "Lambda.TooManyRequestsException", "Cause": "slow down"}},
      "1": {"Return": {"StatusCode": 200, "Payload": {"hello": "mock"}}}},
    "sent": {"0": {"Return": {"MD5OfMessageBody": "m", "MessageId": "id"}}}
  }
}`

func TestMockConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mock.json")
	require.NoError(t, os.WriteFile(path, []byte(mockConfig), 0o600))

	p := stepfunctions.New(func() stepfunctions.Settings { return stepfunctions.Settings{MockConfig: path} })
	l := withTasks(t, p, nil)

	retrying := strings.Replace(lambdaThenSQS, `"Next":"Send"`,
		`"Next":"Send","Retry":[{"ErrorEquals":["Lambda.TooManyRequestsException"],"IntervalSeconds":1}]`, 1)
	machine := l.machine("chain", retrying, nil)

	exec := l.start(machine+"#tc", `{"Name":"ada"}`, nil)
	out := l.awaitEndReal(exec)
	require.Equal(t, statusDone, out[kStatus], "%v", out)
	require.JSONEq(t, `{"MessageId":"id","MD5OfMessageBody":"m"}`, str(t, out[kOutput]))

	types := l.eventTypes(exec)
	require.Contains(t, types, "TaskFailed", "the first mocked call throws")
	require.Equal(t, 2, strings.Count(strings.Join(types, " "), evTaskSucceeded))

	l.fail(opStart, obj{kStateMachineArn: machine + "#other"}, "InvalidName",
		"Invalid mock test case name 'other' for state machine 'chain'.Either the test case is not defined or "+
			"the mock configuration file could not be loaded. See logs for details.")

	// LocalStack's _STATE_MACHINE_ARN_REGEX allows one #<test case> at most, so
	// an ARN with two never reaches _get_local_mock_test_case.
	twice := machine + "#tc#tc"
	l.fail(opStart, obj{kStateMachineArn: twice}, "InvalidArn", "Invalid arn: '"+twice+"'")
	l.fail(opStartSync, obj{kStateMachineArn: twice}, "InvalidArn", "Invalid arn: '"+twice+"'")
}
