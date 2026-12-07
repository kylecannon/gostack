package stepfunctions_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	opStart        = "StartExecution"
	opStartSync    = "StartSyncExecution"
	opDescribeExec = "DescribeExecution"
	opHistory      = "GetExecutionHistory"
	opStop         = "StopExecution"
	opListExec     = "ListExecutions"
	kExecutionArn  = "executionArn"
	kExecutions    = "executions"
	kInput         = "input"
	kStatus        = "status"
	kStatusFilter  = "statusFilter"
	kOutput        = "output"
	kError         = "error"
	kCause         = "cause"
	kEvents        = "events"
	statusRunning  = "RUNNING"
	statusDone     = "SUCCEEDED"
	statusFailed   = "FAILED"
	targetSFN      = "AWSStepFunctions"
	targetLogs     = "Logs_20140328"
	waitHour       = `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":3600,"End":true}}}`
)

// local calls a gateway in process, with no listener, so that it runs inside
// a synctest bubble.
type local struct {
	t *testing.T
	h http.Handler
}

func newLocal(t *testing.T) *local {
	t.Helper()

	return &local{t: t, h: handlerFor(t, stepfunctions.New(nil), nil)}
}

func (l *local) call(target, op string, body any) (int, map[string]any) {
	l.t.Helper()

	return l.callContext(l.t.Context(), target, op, body)
}

// callContext is call with the request's context ctx.
func (l *local) callContext(ctx context.Context, target, op string, body any) (int, map[string]any) {
	payload, err := json.Marshal(body)
	require.NoError(l.t, err)

	signing, contentType := "states", amzJSON10
	if target == targetLogs {
		signing, contentType = "logs", "application/x-amz-json-1.1"
	}

	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/", bytes.NewReader(payload))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-Amz-Target", target+"."+op)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/"+signing+
		"/aws4_request, SignedHeaders=host, Signature=x")

	rec := httptest.NewRecorder()
	l.h.ServeHTTP(rec, req)

	out := map[string]any{}
	if rec.Body.Len() > 0 {
		require.NoError(l.t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	}

	return rec.Code, out
}

func (l *local) ok(op string, body any) map[string]any {
	l.t.Helper()

	status, out := l.call(targetSFN, op, body)
	require.Equal(l.t, http.StatusOK, status, "%s: %v", op, out)

	return out
}

func (l *local) logs(op string, body any) map[string]any {
	l.t.Helper()

	status, out := l.call(targetLogs, op, body)
	require.Equal(l.t, http.StatusOK, status, "%s: %v", op, out)

	return out
}

// fail sends a call that must fail with 400, code and message. An empty
// message is not checked.
func (l *local) fail(op string, body any, code, message string) {
	l.t.Helper()

	status, out := l.call(targetSFN, op, body)
	require.Equal(l.t, http.StatusBadRequest, status, "%s: %v", op, out)
	require.Equal(l.t, code, out["__type"], "%s: %v", op, out)

	if message != "" {
		require.Equal(l.t, message, out[kMessage], "%s: %v", op, out)
	}
}

// machine creates a state machine of definition and returns its ARN.
func (l *local) machine(name, definition string, extra obj) string {
	l.t.Helper()

	body := obj{kName: name, kDefinition: definition, kRoleArn: role}
	maps.Copy(body, extra)

	return str(l.t, l.ok(opCreate, body)[kStateMachineArn])
}

// start starts an execution of machine with input and returns its ARN.
func (l *local) start(machine, input string, extra obj) string {
	l.t.Helper()

	body := obj{kStateMachineArn: machine, kInput: input}
	maps.Copy(body, extra)

	return str(l.t, l.ok(opStart, body)[kExecutionArn])
}

// chain is the history of an execution as id, previous id and type, one
// event a line.
func (l *local) chain(arn string) string {
	l.t.Helper()

	var b strings.Builder

	for _, ev := range list(l.t, l.ok(opHistory, obj{kExecutionArn: arn}), kEvents) {
		b.WriteString(jsonNumber(ev["id"]) + " " + jsonNumber(ev["previousEventId"]) + " " + str(l.t, ev["type"]) + "\n")
	}

	return b.String()
}

// jsonNumber is a whole number as JSON writes it, from an int or a number
// json.Unmarshal read.
func jsonNumber(v any) string { return fmt.Sprint(v) }

// awaitEnd waits, in fake time a second at a time, until the execution has
// stopped running.
func (l *local) awaitEnd(arn string) map[string]any {
	l.t.Helper()

	for range 3600 {
		synctest.Wait()

		out := l.ok(opDescribeExec, obj{kExecutionArn: arn})
		if out[kStatus] != statusRunning {
			return out
		}

		time.Sleep(time.Second)
	}

	l.t.Fatalf("execution %s did not end", arn)

	return nil
}

// allStates runs a Pass, a Choice, a Wait, a Parallel of two branches and a
// Map of one item at a time.
const allStates = `{
  "StartAt": "P",
  "States": {
    "P": {"Type": "Pass", "Next": "C"},
    "C": {"Type": "Choice", "Choices": [{"Variable": "$.go", "BooleanEquals": true, "Next": "W"}], "Default": "F"},
    "F": {"Type": "Fail", "Error": "E"},
    "W": {"Type": "Wait", "Seconds": 1, "Next": "Par"},
    "Par": {"Type": "Parallel", "ResultPath": "$.par", "Next": "M", "Branches": [
      {"StartAt": "B1", "States": {"B1": {"Type": "Pass", "Result": 1, "End": true}}},
      {"StartAt": "B2", "States": {"B2": {"Type": "Pass", "Result": 2, "End": true}}}
    ]},
    "M": {"Type": "Map", "ItemsPath": "$.items", "MaxConcurrency": 1, "ResultPath": "$.m", "End": true,
      "ItemProcessor": {"ProcessorConfig": {"Mode": "INLINE"}, "StartAt": "I",
        "States": {"I": {"Type": "Pass", "End": true}}}}
  }
}`

// allStatesHistory is the history LocalStack records for allStates: a branch
// or an iteration chains from the event that started it, the Parallel's
// succeeded and exited events both follow the last branch event, and a Map's
// next iteration and its succeeded and exited events follow the last
// iteration's last state event (test_parallel_state and
// test_map_state_parameters_legacy in LocalStack's test_base_scenarios).
const allStatesHistory = `1 0 ExecutionStarted
2 0 PassStateEntered
3 2 PassStateExited
4 3 ChoiceStateEntered
5 4 ChoiceStateExited
6 5 WaitStateEntered
7 6 WaitStateExited
8 7 ParallelStateEntered
9 8 ParallelStateStarted
10 9 PassStateEntered
11 10 PassStateExited
12 9 PassStateEntered
13 12 PassStateExited
14 13 ParallelStateSucceeded
15 13 ParallelStateExited
16 15 MapStateEntered
17 16 MapStateStarted
18 17 MapIterationStarted
19 18 PassStateEntered
20 19 PassStateExited
21 20 MapIterationSucceeded
22 20 MapIterationStarted
23 22 PassStateEntered
24 23 PassStateExited
25 24 MapIterationSucceeded
26 25 MapStateSucceeded
27 25 MapStateExited
28 27 ExecutionSucceeded
`

func TestExecutionHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		exec := l.start(l.machine("all", allStates, nil), `{"items":[1,2],"go":true}`, nil)

		// The Wait state holds the execution for one second of fake time.
		time.Sleep(time.Second - time.Nanosecond)
		synctest.Wait()
		require.Equal(t, statusRunning, l.ok(opDescribeExec, obj{kExecutionArn: exec})[kStatus])

		time.Sleep(time.Nanosecond)
		synctest.Wait()

		out := l.ok(opDescribeExec, obj{kExecutionArn: exec})
		require.Equal(t, statusDone, out[kStatus])
		require.JSONEq(t, `{"items":[1,2],"go":true,"par":[1,2],"m":[1,2]}`, str(t, out[kOutput]))
		require.Equal(t, allStatesHistory, l.chain(exec))

		reversed := list(t, l.ok(opHistory, obj{kExecutionArn: exec, "reverseOrder": true}), kEvents)
		require.Equal(t, "ExecutionSucceeded", reversed[0]["type"])
	})
}

func TestExecutionOutcomes(t *testing.T) {
	cases := []struct {
		name, definition, input string
		status, output          string
		err, cause              string
	}{
		{
			name:       "fail state",
			definition: `{"StartAt":"F","States":{"F":{"Type":"Fail","Error":"Boom","Cause":"because"}}}`,
			input:      `{}`, status: statusFailed, err: "Boom", cause: "because",
		},
		{
			name: "paths and intrinsics",
			definition: `{"StartAt":"P","States":{"P":{"Type":"Pass","InputPath":"$.in",
				"Parameters":{"sum.$":"States.MathAdd($.a, $.b)","name.$":"States.Format('n-{}', $.a)"},
				"ResultPath":"$.r","OutputPath":"$.r","End":true}}}`,
			input: `{"in":{"a":1,"b":2}}`, status: statusDone, output: `{"sum":3,"name":"n-1"}`,
		},
		{
			name: "task caught",
			definition: `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke",
				"Catch":[{"ErrorEquals":["States.ALL"],"ResultPath":"$.e","Next":"S"}],"End":true},
				"S":{"Type":"Succeed","OutputPath":"$.e"}}}`,
			input: `{}`, status: statusDone, output: `{"Error":"States.Runtime",` +
				`"Cause":"Parameter validation failed:\nMissing required parameter in input: \"FunctionName\""}`,
		},
		{
			name: "no choice",
			definition: `{"StartAt":"C","States":{"C":{"Type":"Choice",` +
				`"Choices":[{"Variable":"$.x","IsPresent":true,"Next":"D"}]},"D":{"Type":"Succeed"}}}`,
			input: `{}`, status: statusFailed, err: "States.Runtime",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLocal(t)
				exec := l.start(l.machine("m", c.definition, nil), c.input, nil)
				out := l.awaitEnd(exec)

				require.Equal(t, c.status, out[kStatus], "%v", out)

				if c.output != "" {
					require.JSONEq(t, c.output, str(t, out[kOutput]))
				}

				if c.err != "" {
					require.Equal(t, c.err, out[kError])
					require.NotContains(t, out, kOutput)
				}

				if c.cause != "" {
					require.Equal(t, c.cause, out[kCause])
				}
			})
		})
	}
}

func TestStopExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		exec := l.start(l.machine("w", waitHour, nil), `{}`, nil)
		synctest.Wait()

		require.Equal(t, statusRunning, l.ok(opDescribeExec, obj{kExecutionArn: exec})[kStatus])
		l.ok(opStop, obj{kExecutionArn: exec, kError: "E", kCause: "c"})

		out := l.awaitEnd(exec)
		require.Equal(t, "ABORTED", out[kStatus])
		require.Equal(t, "1 0 ExecutionStarted\n2 0 WaitStateEntered\n3 0 ExecutionAborted\n", l.chain(exec))

		// Stopping a stopped execution changes nothing.
		l.ok(opStop, obj{kExecutionArn: exec})
		require.Equal(t, "ABORTED", l.ok(opDescribeExec, obj{kExecutionArn: exec})[kStatus])
	})
}

func TestStartExecutionNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		machine := l.machine("w", waitHour, nil)

		first := l.start(machine, `{"a":1}`, obj{kName: runName})
		require.Equal(t, "arn:aws:states:us-east-1:000000000000:execution:w:run", first)

		// The same name and input while it runs is the same execution.
		require.Equal(t, first, l.start(machine, `{"a":1}`, obj{kName: runName}))
		l.fail(opStart, obj{kStateMachineArn: machine, kInput: `{"a":2}`, kName: runName}, "ExecutionAlreadyExists",
			"Execution Already Exists: '"+first+"'")
		l.fail(opStart, obj{kStateMachineArn: machine, kInput: `{`}, "InvalidExecutionInput", "")
		l.fail(opStart, obj{kStateMachineArn: arnPrefix + "missing"}, "StateMachineDoesNotExist", "")
		l.fail(opDescribeExec, obj{kExecutionArn: "arn:aws:states:us-east-1:000000000000:execution:w:none"},
			"ExecutionDoesNotExist", "")

		l.ok(opStop, obj{kExecutionArn: first})
		synctest.Wait()
	})
}

func TestVariableReferences(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		machine := l.machine("refs", `{"StartAt":"S","States":{"S":{"Type":"Pass","Assign":{"a":1},"Next":"P"},
			"P":{"Type":"Pass","Parameters":{"x.$":"States.MathAdd($a, $a)"},"End":true}}}`, nil)
		want := map[string]any{"P": []any{"a"}}

		require.Equal(t, want, l.ok(opDescribe, obj{kStateMachineArn: machine})["variableReferences"])

		exec := l.start(machine, `{}`, nil)
		require.Equal(t, want, l.ok("DescribeStateMachineForExecution", obj{kExecutionArn: exec})["variableReferences"])
		require.NotContains(t, l.ok(opDescribe, obj{kStateMachineArn: l.machine("plain", passResult, nil)}),
			"variableReferences")
	})
}

// TestVariableReferencesFollowTheDefinition: the references a describe answers
// are those of the definition it answers, after an update, for a published
// version and after a restore.
func TestVariableReferencesFollowTheDefinition(t *testing.T) {
	reads := func(v string) string {
		return `{"StartAt":"P","States":{"P":{"Type":"Pass","Parameters":{"x.$":"$` + v + `"},"End":true}}}`
	}

	p := stepfunctions.New(nil)
	l := &local{t: t, h: handlerFor(t, p, nil)}
	machine := l.machine("refs", reads("a"), nil)
	first := str(t, l.ok(opPublish, obj{kStateMachineArn: machine})[kStateMachineVersionArn])

	l.ok(opUpdate, obj{kStateMachineArn: machine, kDefinition: reads("b")})

	refs := func(l *local, arn string) any {
		return l.ok(opDescribe, obj{kStateMachineArn: arn})["variableReferences"]
	}

	require.Equal(t, map[string]any{"P": []any{"b"}}, refs(l, machine))
	require.Equal(t, map[string]any{"P": []any{"a"}}, refs(l, first))

	var saved bytes.Buffer
	require.NoError(t, p.Snapshot(&saved))

	restored := stepfunctions.New(nil)
	require.NoError(t, restored.Restore(&saved))

	r := &local{t: t, h: handlerFor(t, restored, nil)}

	// The first describes after a restore read the references at once.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			assert.Equal(t, map[string]any{"P": []any{"b"}}, refs(r, machine))
			assert.Equal(t, map[string]any{"P": []any{"a"}}, refs(r, first))
		})
	}

	wg.Wait()
}

// TestVariableReferencesFirstReadRace: DescribeStateMachineForExecution reads
// a machine's references with no State lock held, so the first read of them
// can come from it and from DescribeStateMachine at once.
func TestVariableReferencesFirstReadRace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		machine := l.machine("refs", `{"StartAt":"S","States":{"S":{"Type":"Pass","Assign":{"a":1},"Next":"P"},
			"P":{"Type":"Pass","Parameters":{"x.$":"$a"},"End":true}}}`, nil)
		exec := l.start(machine, `{}`, nil)
		want := map[string]any{"P": []any{"a"}}

		read := func(op string, body obj) {
			status, out := l.call(targetSFN, op, body)
			assert.Equal(t, http.StatusOK, status, "%s: %v", op, out)
			assert.Equal(t, want, out["variableReferences"], op)
		}

		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() { read(opDescribe, obj{kStateMachineArn: machine}) })
			wg.Go(func() { read("DescribeStateMachineForExecution", obj{kExecutionArn: exec}) })
		}

		wg.Wait()
	})
}

func TestStartSyncExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		machine := l.machine("x", passResult, obj{kType: express})

		out := l.ok(opStartSync, obj{kStateMachineArn: machine, kInput: `{}`})
		require.Equal(t, statusDone, out[kStatus])
		require.JSONEq(t, `{"x":1}`, str(t, out[kOutput]))

		exec := str(t, out[kExecutionArn])
		require.True(t, strings.HasPrefix(exec, "arn:aws:states:us-east-1:000000000000:express:x:"), exec)

		l.fail(opDescribeExec, obj{kExecutionArn: exec}, "InvalidArn",
			"Invalid Arn: 'Resource type not valid in this context: express'")
		l.fail(opListExec, obj{kStateMachineArn: machine}, "StateMachineTypeNotSupported", "")

		standard := l.machine("s", passResult, nil)
		l.fail(opStartSync, obj{kStateMachineArn: standard}, "StateMachineTypeNotSupported", "")
	})
}

func TestListExecutions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		waiting := l.machine("w", waitHour, nil)
		older := l.start(waiting, `{}`, obj{kName: "older"})

		time.Sleep(time.Second)

		newer := l.start(waiting, `{}`, obj{kName: "newer"})
		synctest.Wait()
		l.ok(opStop, obj{kExecutionArn: older})
		synctest.Wait()

		all := list(t, l.ok(opListExec, obj{kStateMachineArn: waiting}), kExecutions)
		require.Equal(t, []any{newer, older}, field(all, kExecutionArn), "newest first")

		running := list(t, l.ok(opListExec, obj{kStateMachineArn: waiting, kStatusFilter: statusRunning}), kExecutions)
		require.Equal(t, []any{newer}, field(running, kExecutionArn))

		l.fail(opListExec, obj{kStateMachineArn: waiting, kStatusFilter: "NOPE"}, "ValidationException", "")
		l.fail(opListExec, obj{kStateMachineArn: waiting, kNextToken: strings.Repeat("x", 3097)},
			"ValidationException", "")

		l.ok(opStop, obj{kExecutionArn: newer})
		synctest.Wait()
	})
}

// historyLog is one record of an execution's log.
type historyLog struct {
	ID           string         `json:"id"`
	PreviousID   string         `json:"previous_event_id"`
	Timestamp    string         `json:"event_timestamp"`
	Type         string         `json:"type"`
	ExecutionArn string         `json:"execution_arn"`
	Details      map[string]any `json:"details"`
}

func TestExecutionLogging(t *testing.T) {
	cases := []struct {
		name        string
		level       string
		includeData bool
		types       []string
	}{
		{"all with data", levelAll, true, []string{
			"ExecutionStarted", "PassStateEntered", "PassStateExited",
			"ExecutionSucceeded",
		}},
		{"all without data", levelAll, false, []string{
			"ExecutionStarted", "PassStateEntered", "PassStateExited",
			"ExecutionSucceeded",
		}},
		{"errors only", levelError, true, nil},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLocal(t)
				l.logs("CreateLogGroup", obj{kLogGroupName: logGroup})

				logging := obj{
					kLevel: c.level, kIncludeExecutionData: c.includeData, kDestinations: []any{logDestination(logGroup)},
				}
				machine := l.machine("logged", passResult, obj{kLoggingConfiguration: logging})
				exec := l.start(machine, `{"in":1}`, nil)
				l.awaitEnd(exec)

				records := l.records(machine)
				require.Len(t, records, len(c.types))

				for i, r := range records {
					require.Equal(t, c.types[i], r.Type)
					require.Equal(t, exec, r.ExecutionArn)
					require.Equal(t, jsonNumber(i+1), r.ID)
					require.True(t, strings.HasSuffix(r.Timestamp, "+00:00"), r.Timestamp)
				}

				if len(records) > 0 {
					_, hasInput := records[0].Details[kInput]
					require.Equal(t, c.includeData, hasInput, "%v", records[0].Details)
				}
			})
		})
	}
}

// records are the log records of the executions of machine, in order.
func (l *local) records(machine string) []historyLog {
	l.t.Helper()

	stream := "states/" + strings.ReplaceAll(machine, ":", "/")
	status, out := l.call(targetLogs, "GetLogEvents", obj{kLogGroupName: logGroup, "logStreamName": stream})

	if status != http.StatusOK {
		return nil
	}

	var records []historyLog

	for _, ev := range list(l.t, out, kEvents) {
		var r historyLog
		require.NoError(l.t, json.Unmarshal([]byte(str(l.t, ev[kMessage])), &r))
		records = append(records, r)
	}

	return records
}
