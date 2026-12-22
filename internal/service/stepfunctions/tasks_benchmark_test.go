package stepfunctions_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// The Task state matrix (docs/standards.md, "Benchmarks"): StartSyncExecution
// of an express machine of one Task state through the real gateway handler,
// so ns/op is one service call through internal/inproc, its events and the
// execution around it. Sub-benchmark names carry the axes, for example
//
//	BenchmarkTaskState/task=sqs/input=16KiB/concurrency=16
//
// The task axis is the resource: lambda:invoke of a function that answers its
// payload, the bare function ARN, sqs:sendMessage of the input, and
// lambda:invoke answered by an SFN_MOCK_CONFIG test case, which calls nothing.
// The input axis is the size of the execution input, which the call carries
// and every event copies. At concurrency 16 one iteration is 16 simultaneous
// executions, so ns/op is per sixteen.
var taskMachines = []struct {
	name, definition, testCase string
}{
	{name: "lambda", definition: taskMachine(`"arn:aws:states:::lambda:invoke",
		"Parameters":{"FunctionName":"` + fnARN + `","Payload.$":"$"}`)},
	{name: "bare-lambda", definition: taskMachine(`"` + fnARN + `"`)},
	{name: "sqs", definition: taskMachine(`"arn:aws:states:::sqs:sendMessage",
		"Parameters":{"QueueUrl":"` + queueURL + `","MessageBody.$":"$"}`)},
	{name: "mocked", testCase: "#tc", definition: taskMachine(`"arn:aws:states:::lambda:invoke",
		"Parameters":{"FunctionName":"` + fnARN + `","Payload.$":"$"}`)},
}

func taskMachine(resource string) string {
	return `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":` + resource + `,"End":true}}}`
}

// BenchmarkTaskState runs a machine of one Task state to its end on each call,
// across the task, input and concurrency axes.
func BenchmarkTaskState(b *testing.B) {
	mock := filepath.Join(b.TempDir(), "mock.json")
	require.NoError(b, os.WriteFile(mock, []byte(`{"StateMachines":{"sync":{"TestCases":{"tc":{"T":"r"}}}},`+
		`"MockedResponses":{"r":{"0-9999999":{"Return":{"StatusCode":200,"Payload":{}}}}}}`), 0o600))

	for _, m := range taskMachines {
		for _, in := range syncInputs {
			for _, callers := range []int{1, 16} {
				name := fmt.Sprintf("task=%s/input=%s/concurrency=%d", m.name, in.name, callers)

				b.Run(name, func(b *testing.B) { benchTask(b, mock, m.definition, m.testCase, in.input, callers) })
			}
		}
	}
}

// serveOnce serves one call of target's op, signed for signing, that must
// answer 200, and returns its body.
func serveOnce(b *testing.B, h http.Handler, target, signing, op string, body any) map[string]any {
	b.Helper()

	req := httptest.NewRequestWithContext(b.Context(), http.MethodPost, "/", bytes.NewReader(marshal(b, body)))
	req.Header.Set("Content-Type", amzJSON10)
	req.Header.Set("X-Amz-Target", target+"."+op)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/"+signing+
		"/aws4_request, SignedHeaders=host, Signature=x")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(b, http.StatusOK, rec.Code, "%s: %s", op, rec.Body.String())

	out := map[string]any{}
	require.NoError(b, json.Unmarshal(rec.Body.Bytes(), &out))

	return out
}

func echo(payload []byte) (int, string, string) { return http.StatusOK, "", string(payload) }

func benchTask(b *testing.B, mock, definition, testCase, input string, callers int) {
	p := stepfunctions.New(func() stepfunctions.Settings { return stepfunctions.Settings{MockConfig: mock} })
	h := tasksHandler(b, p, map[string]fakeFunction{fnARN: echo})

	serveOnce(b, h, "AmazonSQS", "sqs", "CreateQueue", obj{kQueueName: queueName})
	require.NoError(b, send(h, newSink(), opCreate,
		marshal(b, obj{kName: "sync", kDefinition: definition, kRoleArn: role, kType: express})))

	start := obj{kStateMachineArn: arnPrefix + "sync" + testCase, kInput: input}
	body := marshal(b, start)

	// A failed execution answers 200 too: the cell must measure one that
	// succeeds.
	out := serveOnce(b, h, targetSFN, "states", opStartSync, start)
	require.Equal(b, statusDone, out[kStatus], "%v", out)
	sinks := make([]*sink, callers)

	for caller := range callers {
		sinks[caller] = newSink()
	}

	b.SetBytes(int64(len(input) * callers))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(callers, func(caller int) error {
			return send(h, sinks[caller], opStartSync, body)
		})
		require.NoError(b, err)
	}
}
