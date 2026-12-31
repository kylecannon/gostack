package stepfunctions_test

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

const (
	opTestState  = "TestState"
	kNextState   = "nextState"
	kInspection  = "inspectionData"
	kDefinitn    = "definition"
	kInspLevel   = "inspectionLevel"
	kStateName   = "stateName"
	kMock        = "mock"
	statusOK     = "SUCCEEDED"
	levelDebug   = "DEBUG"
	levelTrace   = "TRACE"
	levelInfo    = "INFO"
	kContext     = "context"
	kVariables   = "variables"
	kAfterArgs   = "afterArguments"
	kCatchIndex  = "catchIndex"
	kRetryIndex  = "retryIndex"
	payloadX     = `{"Payload":"x"}`
	passEnd      = `{"Type":"Pass","End":true}`
	boom         = "Boom"
	keyName      = "Name"
	kErrorOutput = "errorOutput"
	kStateConfig = "stateConfiguration"
	kRetryCount  = "retrierRetryCount"
	inputV1      = `{"v":1}`
	resultValue  = "result value"
	kResultKey   = "resultKey"
	kResult      = "result"
	kMaxConc     = "maxConcurrency"
	statusCaught = "CAUGHT_ERROR"

	queryEvalError = "States.QueryEvaluationError"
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

	out := l.ok(opTestState, obj{kDefinitn: def, kStateName: "A", kInput: inputV1, kInspLevel: levelDebug})
	require.Equal(t, statusOK, out[kStatus])
	require.Equal(t, "B", out[kNextState])
	require.Equal(t, obj{kInput: obj{"v": 1.0}}, inspected(t, out))

	out = l.ok(opTestState, obj{kDefinitn: def, kStateName: "B", kInput: `{}`})
	require.Equal(t, statusFailed, out[kStatus])
	require.Equal(t, "E", out[kError])
	require.Equal(t, "C", out["cause"])

	l.fail(opTestState, obj{kDefinitn: def, kStateName: "dne", kInput: `{}`}, "ValidationException",
		"State not found in definition")
}

func TestTestState_TaskCallsLambda(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Task","Resource":"` + fnARN + `","Next":"After"}`

	out := l.ok(opTestState, obj{
		kDefinitn: def, kInput: `{"Name":"Ada"}`, kRoleArn: role, kInspLevel: levelDebug,
	})
	require.Equal(t, statusOK, out[kStatus])
	require.Equal(t, "After", out[kNextState])
	require.JSONEq(t, `{"hello":"Ada"}`, str(t, out[kOutput]))

	got := inspected(t, out)
	require.Equal(t, obj{keyName: "Ada"}, member(t, got, "afterParameters"))
	require.Contains(t, got, kResult)
	require.Contains(t, got, "afterResultPath")

	l.fail(opTestState, obj{kDefinitn: def, kInput: `{}`}, "ValidationException",
		"RoleArn must be specified when testing a Task state")
}

func TestTestState_MockedTaskAndCatch(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Parameters":{"FunctionName":"f"},` +
		`"Catch":[{"ErrorEquals":["Boom"],"Next":"Handle"}],"End":true}`

	out := l.ok(opTestState, obj{kDefinitn: def, kInput: `{}`, kMock: obj{kResult: payloadX}})
	require.Equal(t, statusOK, out[kStatus])
	require.JSONEq(t, payloadX, str(t, out[kOutput]))

	out = l.ok(opTestState, obj{
		kDefinitn: def, kInput: `{}`, kInspLevel: levelDebug,
		kMock: obj{kErrorOutput: obj{kError: boom, kCause: "it broke"}},
	})
	require.Equal(t, statusCaught, out[kStatus])
	require.Equal(t, "Handle", out[kNextState])
	require.Equal(t, boom, out[kError])
	require.Equal(t, obj{kCatchIndex: 0.0}, member(t, inspected(t, out), "errorDetails"))
}

func TestTestState_RetryAndValidation(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Parameters":{"FunctionName":"f"},` +
		`"Retry":[{"ErrorEquals":["Boom"],"IntervalSeconds":2,"MaxAttempts":3,"BackoffRate":2.0}],"End":true}`
	mock := obj{kErrorOutput: obj{kError: boom, kCause: "c"}}

	out := l.ok(opTestState, obj{
		kDefinitn: def, kInput: `{}`, kMock: mock, kInspLevel: levelDebug, kStateConfig: obj{kRetryCount: 1},
	})
	require.Equal(t, "RETRIABLE", out[kStatus])
	require.Equal(t, obj{kRetryIndex: 0.0, "retryBackoffIntervalSeconds": 4.0},
		member(t, inspected(t, out), "errorDetails"))

	out = l.ok(opTestState, obj{
		kDefinitn: def, kInput: `{}`, kMock: mock, kStateConfig: obj{kRetryCount: 3},
	})
	require.Equal(t, statusFailed, out[kStatus])

	l.fail(opTestState, obj{kDefinitn: passEnd, kMock: obj{kResult: `1`}}, "ValidationException",
		"State type 'Pass' is not supported when a mock is specified")
	parallel := `{"Type":"Parallel","Branches":[{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}}],"End":true}`
	l.fail(opTestState, obj{kDefinitn: parallel}, "InvalidDefinition",
		"TestState API does not support Map or Parallel states. "+
			"Supported state types include: [Task, Wait, Pass, Succeed, Fail, Choice]")
}

func TestTestState_ChoiceAndFail(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Choice","Choices":[{"Variable":"$.v","NumericEquals":1,"Next":"One"}],"Default":"Other"}`

	out := l.ok(opTestState, obj{kDefinitn: def, kInput: inputV1, kInspLevel: levelTrace})
	require.Equal(t, "One", out[kNextState])
	require.Equal(t, obj{kInput: obj{"v": 1.0}, "afterInputPath": obj{"v": 1.0}}, inspected(t, out))
}

func TestTestState_JSONataStateWithoutExpressions(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"QueryLanguage":"JSONata","StartAt":"A","States":{"A":{"Type":"Pass","Next":"B"},` +
		`"B":{"Type":"Fail","Error":"E","Cause":"C"}}}`

	out := l.ok(opTestState, obj{kDefinitn: def, kStateName: "A", kInput: inputV1, kInspLevel: levelTrace})
	require.Equal(t, statusOK, out[kStatus])
	require.Equal(t, "B", out[kNextState])
	require.Equal(t, obj{kInput: obj{"v": 1.0}}, inspected(t, out))

	literal := `{"QueryLanguage":"JSONata","Type":"Pass","Output":{"a.$":"$","b":" {% x %} "},"End":true}`
	out = l.ok(opTestState, obj{kDefinitn: literal, kInput: `{"v":1}`})
	require.JSONEq(t, `{"a.$":"$","b":" {% x %} "}`, str(t, out[kOutput]))

	retry := `{"QueryLanguage":"JSONata","Type":"Task","Resource":"arn:aws:states:::lambda:invoke",` +
		`"Arguments":{"FunctionName":"f"},"Retry":[{"ErrorEquals":["Boom"],"MaxAttempts":5}],"End":true}`
	out = l.ok(opTestState, obj{
		kDefinitn: retry, kInput: `{}`, kInspLevel: levelDebug, kStateConfig: obj{kRetryCount: 5},
		kMock: obj{kErrorOutput: obj{kError: boom, kCause: "c"}},
	})
	require.Equal(t, statusFailed, out[kStatus])
	require.Equal(t,
		obj{kInput: obj{}, kAfterArgs: obj{"FunctionName": "f"}, "errorDetails": obj{kRetryIndex: 0.0}},
		inspected(t, out))
}

func TestTestState_JSONataExpressions(t *testing.T) {
	l := newTestStateLocal(t)

	pass := `{"QueryLanguage":"JSONata","Type":"Pass","End":true,"Output":{"v":"{% $states.input.v + $x %}"}}`
	out := l.ok(opTestState, obj{
		kDefinitn: pass, kInput: inputV1, kInspLevel: levelTrace, kVariables: `{"x":2}`,
	})
	require.Equal(t, statusOK, out[kStatus])
	require.JSONEq(t, `{"v":3}`, str(t, out[kOutput]))
	require.Equal(t, obj{kInput: obj{"v": 1.0}, kVariables: obj{"x": 2.0}}, inspected(t, out))

	task := `{"QueryLanguage":"JSONata","Type":"Task","Resource":"arn:aws:states:::lambda:invoke","End":true,` +
		`"Arguments":{"FunctionName":"f","Payload":"{% $states.context.Execution.Name & $states.input.v %}"},` +
		`"Output":"{% $states.result.Payload %}",` +
		`"Catch":[{"ErrorEquals":["States.ALL"],"Output":"{% $states.errorOutput.Cause %}","Next":"C"}]}`
	arguments := obj{"FunctionName": "f", "Payload": "given1"}
	request := func(mock obj) obj {
		return obj{
			kDefinitn: task, kInput: inputV1, kInspLevel: levelTrace, kMock: mock,
			kContext: `{"Execution":{"Name":"given"}}`,
		}
	}

	out = l.ok(opTestState, request(obj{kResult: payloadX}))
	require.Equal(t, statusOK, out[kStatus])
	require.JSONEq(t, `"x"`, str(t, out[kOutput]))
	require.Equal(t, obj{kInput: obj{"v": 1.0}, kAfterArgs: arguments, kResult: obj{"Payload": "x"}}, inspected(t, out))

	out = l.ok(opTestState, request(obj{kErrorOutput: obj{kError: boom, kCause: "c"}}))
	require.Equal(t, statusCaught, out[kStatus])
	require.JSONEq(t, `"c"`, str(t, out[kOutput]))
	require.Equal(t, obj{
		kInput: obj{"v": 1.0}, kAfterArgs: arguments, "errorDetails": obj{kCatchIndex: 0.0},
	}, inspected(t, out))

	fails := `{"QueryLanguage":"JSONata","Type":"Pass","Output":"{% $nope %}","End":true}`
	out = l.ok(opTestState, obj{kDefinitn: fails, kInput: `{}`})
	require.Equal(t, statusFailed, out[kStatus])
	require.Equal(t, queryEvalError, out[kError])
}

// The execution of a tested state has its name last in its ARN.
func TestTestState_ExecutionInTheContextObject(t *testing.T) {
	l := newTestStateLocal(t)

	for _, def := range []string{
		`{"QueryLanguage":"JSONata","Type":"Pass","Output":"{% $states.context.Execution %}","End":true}`,
		`{"Type":"Pass","Parameters":{"Id.$":"$$.Execution.Id","Name.$":"$$.Execution.Name"},"End":true}`,
	} {
		out := l.ok(opTestState, obj{kDefinitn: def})

		var exec struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
		}
		require.NoError(t, json.Unmarshal([]byte(str(t, out[kOutput])), &exec))
		require.Regexp(t, `^arn:aws:states:us-east-1:000000000000:express:TestState-\w+:`+exec.Name+`$`, exec.ID)
	}
}

func TestTestState_JSONataMap(t *testing.T) {
	const caught = `,"Catch":[{"ErrorEquals":["States.ALL"],"Output":"{% $states.errorOutput.Error %}","Next":"C"}]`

	l := newTestStateLocal(t)
	request := func(fields string, failures int) obj {
		return obj{
			kDefinitn: `{"QueryLanguage":"JSONata","Type":"Map","ItemProcessor":{"StartAt":"P","States":{
				"P":{"Type":"Pass","End":true}}},"End":true,` + fields + `}`,
			kInput: `{"list":[1,2],"n":2}`, kInspLevel: levelTrace, kMock: obj{kResult: `[3,4]`},
			kStateConfig: obj{"mapIterationFailureCount": failures},
		}
	}
	input := obj{"list": []any{1.0, 2.0}, "n": 2.0}

	out := l.ok(opTestState, request(`"Items":"{% $states.input.list %}","Output":"{% $sum($states.result) %}"`, 0))
	require.Equal(t, statusOK, out[kStatus])
	require.JSONEq(t, `7`, str(t, out[kOutput]))
	require.Equal(t, obj{kInput: input, kMaxConc: 0.0}, inspected(t, out))

	tolerant := `"Items":"{% $states.input.list %}","MaxConcurrency":"{% $states.input.n %}",` +
		`"ToleratedFailureCount":"{% $states.input.n - 1 %}","ToleratedFailurePercentage":"{% 10 * 2.5 %}"` + caught
	read := obj{
		kInput: input, kMaxConc: 2.0, "toleratedFailureCount": 1.0, "toleratedFailurePercentage": 25.0,
	}

	out = l.ok(opTestState, request(tolerant, 1))
	require.Equal(t, statusOK, out[kStatus])
	require.JSONEq(t, `[3,4]`, str(t, out[kOutput]))
	require.Equal(t, read, inspected(t, out))

	out = l.ok(opTestState, request(tolerant, 2))
	require.Equal(t, statusCaught, out[kStatus])
	require.JSONEq(t, `"States.ExceedToleratedFailureThreshold"`, str(t, out[kOutput]))

	read["errorDetails"] = obj{kCatchIndex: 0.0}
	require.Equal(t, read, inspected(t, out))

	out = l.ok(opTestState, request(`"Items":"{% $states.input.n %}"`, 0))
	require.Equal(t, statusFailed, out[kStatus])
	require.Equal(t, queryEvalError, out[kError])
}

// A Parallel state's Arguments are not in the inspection data, as AWS leaves
// them out.
func TestTestState_JSONataParallel(t *testing.T) {
	l := newTestStateLocal(t)
	parallel := func(arguments string) obj {
		return obj{
			kDefinitn: `{"QueryLanguage":"JSONata","Type":"Parallel","Arguments":"` + arguments + `",` +
				`"Output":["{% $states.input.v %}","{% $states.result %}"],` +
				`"Branches":[{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}}],"End":true}`,
			kInput: inputV1, kInspLevel: levelTrace, kMock: obj{kResult: `[5]`},
		}
	}

	out := l.ok(opTestState, parallel(`{% $states.input.v %}`))
	require.Equal(t, statusOK, out[kStatus])
	require.JSONEq(t, `[1,[5]]`, str(t, out[kOutput]))
	require.Equal(t, obj{kInput: obj{"v": 1.0}}, inspected(t, out))

	out = l.ok(opTestState, parallel(`{% $nope %}`))
	require.Equal(t, statusFailed, out[kStatus])
	require.Equal(t, queryEvalError, out[kError])
}

func TestTestState_FindsAStateInsideAParallelBranch(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"StartAt":"P","States":{"P":{"Type":"Parallel","End":true,"Branches":[` +
		`{"StartAt":"Inner","States":{"Inner":{"Type":"Pass","Result":1,"End":true}}}]}}}`

	out := l.ok(opTestState, obj{kDefinitn: def, kStateName: "Inner", kInput: `{}`})
	require.Equal(t, statusOK, out[kStatus])
	require.JSONEq(t, `1`, str(t, out[kOutput]))
}

func TestTestState_ContextObject(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Parameters":{"FunctionName":"f",` +
		`"Payload":{"name.$":"$$.Execution.Name","bare.$":"$$.State"}},"ResultPath":"$.ctx","End":true}`
	mock := obj{kResult: payloadX}
	call := func(ctx string) obj {
		return obj{kDefinitn: def, kInput: `{}`, kMock: mock, kContext: ctx, kInspLevel: levelTrace}
	}

	out := l.ok(opTestState, call(`{"Execution":{"Name":"mine"},"State":{}}`))
	require.Equal(t, statusOK, out[kStatus])
	require.Equal(t, obj{"name": "mine", "bare": obj{}}, member(t, inspected(t, out), "afterParameters")["Payload"])

	l.fail(opTestState, call(`{"Execution":{"Id":1}}`), "ValidationException",
		"Invalid Context object provided: Execution.Id must be a string")
	l.fail(opTestState, call(`{"Execution":{"pokemon":"x"}}`), "ValidationException",
		"Invalid Context object provided: Field 'pokemon' is not allowed")
	l.fail(opTestState, call(`{"Map":{}}`), "ValidationException",
		"Invalid Context object provided: 'Map' field is not supported when mocking a Context object")
}

func TestTestState_MockedMapRecordsWhatItRead(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Map","ItemsPath":"$.Values","ToleratedFailureCount":2,"MaxConcurrency":3,` +
		`"ItemProcessor":{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}},"End":true}`

	out := l.ok(opTestState, obj{
		kDefinitn: def, kInput: `{"Values":["a","b"]}`, kInspLevel: levelTrace, kMock: obj{kResult: `[1,2]`},
	})
	require.Equal(t, statusOK, out[kStatus])
	require.JSONEq(t, `[1, 2]`, str(t, out[kOutput]))

	data, ok := out[kInspection].(map[string]any)
	require.True(t, ok)
	require.InDelta(t, 3.0, data[kMaxConc], 0)
	require.InDelta(t, 2.0, data["toleratedFailureCount"], 0)
	require.JSONEq(t, `["a","b"]`, str(t, data["afterItemsPath"]))
}

func TestTestState_MockedResultIsCheckedAgainstTheAPIShape(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Task","Resource":"arn:aws:states:::events:putEvents","Parameters":{"Entries":[]},"End":true}`
	mock := func(result string, extra obj) obj {
		m := obj{kResult: result}
		maps.Copy(m, extra)

		return obj{kDefinitn: def, kInput: `{}`, kMock: m}
	}

	l.fail(opTestState, mock(`{"Entries":"not a list"}`, nil), "ValidationException",
		"Mock result schema validation error: Field 'Entries' must be an array")
	l.fail(opTestState, mock(`{"Entries":[{"EventId":["x"]}]}`, nil), "ValidationException",
		"Mock result schema validation error: Field 'EventId' must be a string")

	out := l.ok(opTestState, mock(`{"random":"json"}`, nil))
	require.Equal(t, statusOK, out[kStatus])

	out = l.ok(opTestState, mock(`{"Entries":"not a list"}`, obj{"fieldValidationMode": "NONE"}))
	require.Equal(t, statusOK, out[kStatus])

	start := `{"Type":"Task","Resource":"arn:aws:states:::states:startExecution","Parameters":{},"End":true}`
	l.fail(opTestState, obj{kDefinitn: start, kMock: obj{kResult: `{}`}}, "ValidationException",
		"Mock result schema validation error: Required field 'ExecutionArn' is missing")
}
