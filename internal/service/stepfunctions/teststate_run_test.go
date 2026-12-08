package stepfunctions_test

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTestState_TokenNeverTouchesTheSharedRegistry(t *testing.T) {
	l := newTestStateLocal(t)
	l.sqsCall("CreateQueue", obj{kQueueName: queueName})
	machine := l.machine("callback", callback, nil)
	exec := l.start(machine, `{}`, nil)
	token := l.token()

	def := `{"Type":"Task","Resource":"arn:aws:states:::sqs:sendMessage.waitForTaskToken","Parameters":{` +
		`"QueueUrl":"` + queueURL + `","MessageBody":{"token.$":"$$.Task.Token"}},"End":true}`
	req := obj{
		kDefinitn: def, kInput: `{}`, kInspLevel: levelTrace,
		kMock:    obj{kResult: `{"MessageId":"m","MD5OfMessageBody":"x"}`},
		kContext: `{"Task":{"Token":"` + token + `"}}`,
	}

	var wg sync.WaitGroup

	answers := make([]map[string]any, 2)

	for i := range answers {
		wg.Go(func() { _, answers[i] = l.call(targetSFN, opTestState, req) })
	}

	wg.Wait()

	for _, out := range answers {
		require.Equal(t, statusOK, out[kStatus], "%v", out)

		body := member(t, inspected(t, out), "afterParameters")["MessageBody"]
		require.Equal(t, obj{"token": token}, body)
	}

	// The execution that waits on the token still answers to it.
	l.ok(opSendSuccess, obj{kTaskToken: token, kOutput: `{"done":true}`})

	out := l.awaitEndReal(exec)
	require.Equal(t, statusDone, out[kStatus], "%v", out)
	require.JSONEq(t, `{"done":true}`, str(t, out[kOutput]))
}

func TestTestState_MapIterationFailureCount(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Map","ItemsPath":"$.Values","ToleratedFailureCount":2,` +
		`"ItemProcessor":{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}},` +
		`"Catch":[{"ErrorEquals":["States.ExceedToleratedFailureThreshold"],"Next":"H"}],"End":true}`
	req := func(failed int) obj {
		return obj{
			kDefinitn: def, kInput: `{"Values":[1,2,3]}`, kInspLevel: levelDebug, kMock: obj{kResult: `[0,0,0]`},
			kStateConfig: obj{"mapIterationFailureCount": failed},
		}
	}

	out := l.ok(opTestState, req(3))
	require.Equal(t, "CAUGHT_ERROR", out[kStatus])
	require.Equal(t, "H", out[kNextState])
	require.Equal(t, "States.ExceedToleratedFailureThreshold", out[kError])
	require.Equal(t, "The specified tolerated failure threshold was exceeded", out[kCause])
	require.Equal(t, obj{"catchIndex": 0.0}, member(t, inspected(t, out), "errorDetails"))

	out = l.ok(opTestState, req(2))
	require.Equal(t, statusOK, out[kStatus])
}

func TestTestState_MockedUnbuiltTaskReadsParametersFirst(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Task","Resource":"arn:aws:states:::dynamodb:putItem","Parameters":{` +
		`"TableName":"t","Item.$":"$.item"},"End":true}`

	out := l.ok(opTestState, obj{
		kDefinitn: def, kInput: `{"item":{"id":{"S":"1"}}}`, kInspLevel: levelDebug, kMock: obj{kResult: `{}`},
	})
	require.Equal(t, statusOK, out[kStatus])
	require.Equal(t, obj{"TableName": "t", "Item": obj{"id": obj{"S": "1"}}}, inspected(t, out)["afterParameters"])

	out = l.ok(opTestState, obj{kDefinitn: def, kInput: `{}`, kMock: obj{kResult: `{}`}})
	require.Equal(t, "FAILED", out[kStatus])
	require.Equal(t, "States.Runtime", out[kError])
}

func TestTestState_ContextReplacedAsAWholeAndOnlyWithAMock(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Parameters":{"FunctionName":"f",` +
		`"Payload.$":"$$"},"End":true}`
	base := obj{kDefinitn: def, kInput: `{}`, kInspLevel: levelDebug, kMock: obj{kResult: payloadX}}

	base[kContext] = `{}`
	out := l.ok(opTestState, base)
	require.Equal(t, obj{}, member(t, inspected(t, out), "afterParameters")["Payload"])

	base[kContext] = `{"Execution":{"Input":[1,2]}}`
	out = l.ok(opTestState, base)
	require.Equal(t, obj{"Execution": obj{"Input": []any{1.0, 2.0}}},
		member(t, inspected(t, out), "afterParameters")["Payload"])

	bad := obj{kDefinitn: def, kInput: `{}`, kMock: base[kMock], kContext: `{"State":{"RetryCount":"x"}}`}
	l.fail(opTestState, bad, "ValidationException", "Invalid Context object provided: State.RetryCount must be a integer")

	// Without a mock the context is not read.
	out = l.ok(opTestState, obj{kDefinitn: passEnd, kInput: `{}`, kContext: `{"Pokedex":{}}`})
	require.Equal(t, statusOK, out[kStatus])
}

func TestTestState_BareLambdaIsInvokedAndRetryIndexIsTheLastTried(t *testing.T) {
	l := newTestStateLocal(t)
	def := `{"Type":"Task","Resource":"` + fnARN + `","Next":"A"}`

	out := l.ok(opTestState, obj{
		kDefinitn: def, kInput: `{"Name":"Ada"}`, kMock: obj{kResult: `"mocked"`},
	})
	require.JSONEq(t, `{"hello":"Ada"}`, str(t, out[kOutput]))

	retry := `{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Parameters":{"FunctionName":"f"},` +
		`"Retry":[{"ErrorEquals":["A"]},{"ErrorEquals":["B"]}],"End":true}`
	out = l.ok(opTestState, obj{
		kDefinitn: retry, kInput: `{}`, kInspLevel: levelDebug,
		kMock: obj{kErrorOutput: obj{kError: "Other", kCause: "c"}},
	})
	require.Equal(t, "FAILED", out[kStatus])
	require.Equal(t, obj{kRetryIndex: 1.0}, member(t, inspected(t, out), "errorDetails"))
}
