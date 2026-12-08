package stepfunctions_test

import (
	"encoding/json"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

const (
	opTestState = "TestState"
	kNextState  = "nextState"
	kInspection = "inspectionData"
	kDefinitn   = "definition"
	kInspLevel  = "inspectionLevel"
	kStateName  = "stateName"
	kMock       = "mock"
	statusOK    = "SUCCEEDED"
	levelDebug  = "DEBUG"
	levelTrace  = "TRACE"
	levelInfo   = "INFO"
	boom        = "Boom"
	resultValue = "result value"
	kResultKey  = "resultKey"
	kResult     = "result"
)

func newTestStateLocal(t *testing.T) *local {
	t.Helper()

	return withTasks(t, stepfunctions.New(nil), map[string]fakeFunction{fnARN: greet})
}

// inspected parses the inspection data of an answer into members.
func inspected(t *testing.T, out map[string]any) map[string]any {
	t.Helper()

	d, ok := out[kInspection].(map[string]any)
	require.True(t, ok, "no inspection data in %v", out)

	parsed := map[string]any{}

	for k, v := range d {
		s, isString := v.(string)
		if !isString {
			parsed[k] = v

			continue
		}

		var j any
		if json.Unmarshal([]byte(s), &j) == nil {
			parsed[k] = j
		} else {
			parsed[k] = s
		}
	}

	return parsed
}

// member is the object under key of a parsed answer.
func member(t *testing.T, m map[string]any, key string) map[string]any {
	t.Helper()

	o, ok := m[key].(map[string]any)
	require.True(t, ok, "%s is not an object in %v", key, m)

	return o
}

func TestTestState_PassWithInspection(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Pass","Result":{"resultKey":"result value"},"End":true}`

	out := l.ok(opTestState, obj{kDefinitn: def, kInput: `{"Value":"HelloWorld"}`, kInspLevel: levelInfo})
	require.Equal(t, statusOK, out[kStatus])
	require.JSONEq(t, `{"resultKey":"result value"}`, str(t, out[kOutput]))
	require.NotContains(t, out, kInspection)

	out = l.ok(opTestState, obj{kDefinitn: def, kInput: `{"Value":"HelloWorld"}`, kInspLevel: levelTrace})
	require.Equal(t, obj{
		kInput:                obj{"Value": "HelloWorld"},
		kResult:               obj{kResultKey: resultValue},
		"afterResultSelector": obj{kResultKey: resultValue},
		"afterResultPath":     obj{kResultKey: resultValue},
	}, inspected(t, out))
}

func TestTestState_NextStateOfAMachine(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"StartAt":"A","States":{"A":{"Type":"Pass","Next":"B"},"B":{"Type":"Fail","Error":"E","Cause":"C"}}}`

	out := l.ok(opTestState, obj{kDefinitn: def, kStateName: "A", kInput: `{"v":1}`, kInspLevel: levelDebug})
	require.Equal(t, statusOK, out[kStatus])
	require.Equal(t, "B", out[kNextState])
	require.Equal(t, obj{kInput: obj{"v": 1.0}}, inspected(t, out))

	out = l.ok(opTestState, obj{kDefinitn: def, kStateName: "B", kInput: `{}`})
	require.Equal(t, "FAILED", out[kStatus])
	require.Equal(t, "E", out["error"])
	require.Equal(t, "C", out["cause"])

	l.fail(opTestState, obj{kDefinitn: def, kStateName: "dne", kInput: `{}`}, "ValidationException",
		"State not found in definition")
}

func TestTestState_TaskCallsLambda(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Task","Resource":"` + fnARN + `","Next":"After"}`

	out := l.ok(opTestState, obj{
		kDefinitn: def, kInput: `{"Name":"Ada"}`, "roleArn": role, kInspLevel: levelDebug,
	})
	require.Equal(t, statusOK, out[kStatus])
	require.Equal(t, "After", out[kNextState])
	require.JSONEq(t, `{"hello":"Ada"}`, str(t, out[kOutput]))

	got := inspected(t, out)
	require.Equal(t, obj{"Name": "Ada"}, member(t, got, "afterParameters"))
	require.Contains(t, got, kResult)
	require.Contains(t, got, "afterResultPath")

	l.fail(opTestState, obj{kDefinitn: def, kInput: `{}`}, "ValidationException",
		"RoleArn must be specified when testing a Task state")
}

func TestTestState_MockedTaskAndCatch(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Parameters":{"FunctionName":"f"},` +
		`"Catch":[{"ErrorEquals":["Boom"],"Next":"Handle"}],"End":true}`

	out := l.ok(opTestState, obj{kDefinitn: def, kInput: `{}`, kMock: obj{kResult: `{"Payload":"x"}`}})
	require.Equal(t, statusOK, out[kStatus])
	require.JSONEq(t, `{"Payload":"x"}`, str(t, out[kOutput]))

	out = l.ok(opTestState, obj{
		kDefinitn: def, kInput: `{}`, kInspLevel: levelDebug,
		kMock: obj{"errorOutput": obj{"error": boom, "cause": "it broke"}},
	})
	require.Equal(t, "CAUGHT_ERROR", out[kStatus])
	require.Equal(t, "Handle", out[kNextState])
	require.Equal(t, boom, out["error"])
	require.Equal(t, obj{"catchIndex": 0.0}, member(t, inspected(t, out), "errorDetails"))
}

func TestTestState_RetryAndValidation(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Parameters":{"FunctionName":"f"},` +
		`"Retry":[{"ErrorEquals":["Boom"],"IntervalSeconds":2,"MaxAttempts":3,"BackoffRate":2.0}],"End":true}`
	mock := obj{"errorOutput": obj{"error": boom, "cause": "c"}}

	out := l.ok(opTestState, obj{
		kDefinitn: def, kInput: `{}`, kMock: mock, kInspLevel: levelDebug, "stateConfiguration": obj{"retrierRetryCount": 1},
	})
	require.Equal(t, "RETRIABLE", out[kStatus])
	require.Equal(t, obj{"retryIndex": 0.0, "retryBackoffIntervalSeconds": 4.0},
		member(t, inspected(t, out), "errorDetails"))

	out = l.ok(opTestState, obj{
		kDefinitn: def, kInput: `{}`, kMock: mock, "stateConfiguration": obj{"retrierRetryCount": 3},
	})
	require.Equal(t, "FAILED", out[kStatus])

	l.fail(opTestState, obj{kDefinitn: `{"Type":"Pass","End":true}`, kMock: obj{kResult: `1`}}, "ValidationException",
		"State type 'Pass' is not supported when a mock is specified")
	parallel := `{"Type":"Parallel","Branches":[{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}}],"End":true}`
	l.fail(opTestState, obj{kDefinitn: parallel}, "InvalidDefinition",
		"TestState API does not support Map or Parallel states. "+
			"Supported state types include: [Task, Wait, Pass, Succeed, Fail, Choice]")
}

func TestTestState_ChoiceAndFail(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Choice","Choices":[{"Variable":"$.v","NumericEquals":1,"Next":"One"}],"Default":"Other"}`

	out := l.ok(opTestState, obj{kDefinitn: def, kInput: `{"v":1}`, kInspLevel: levelTrace})
	require.Equal(t, "One", out[kNextState])
	require.Equal(t, obj{kInput: obj{"v": 1.0}, "afterInputPath": obj{"v": 1.0}}, inspected(t, out))
}
