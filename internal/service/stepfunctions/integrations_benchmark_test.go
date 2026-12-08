package stepfunctions_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// The service integration matrix (docs/standards.md, "Benchmarks"):
// StartSyncExecution of an express machine of one Task state through the real
// gateway handler, so ns/op is one service call through internal/inproc, its
// answer as the state's output and the execution around it. Sub-benchmark
// names carry the axes, for example
//
//	BenchmarkIntegrationTask/task=sdk-s3/input=small/concurrency=16
//
// The task axis is the integration and, for aws-sdk, the wire protocol it
// writes: dynamodb:putItem (json, the optimized integration), sns:publish
// (query, optimized), and aws-sdk dynamodb:putItem (json), sns:publish (query)
// and s3:putObject (rest-xml), each built from the service's model. The input
// axis is the execution input, which the SNS and S3 tasks send whole (as its
// JSON) and of which the DynamoDB tasks write the padded field. At
// concurrency 16 one iteration is 16 simultaneous executions, so ns/op is per
// sixteen.
//
// states:startExecution .sync is left out: an express machine cannot wait for
// a child, and a standard parent waits 500 ms between polls of a child that
// is still running, so one operation is never under 8 ms.
//
// The 16 KiB input runs at concurrency 1 only for the tasks in slowAt16KiB
// (tooSlowToGate): at 16, on a 4 CPU container at 500ms benchtime, dynamodb
// took 8.8 and 11.9 ms, sns 12.7 and 13.2, sdk-dynamodb 10.3 and 11.0,
// sdk-sns 12.5 and 13.7, and sdk-s3 7.95 and 8.01, so the payload axis at 16
// is the small input for each of them.
var integrationTasks = []struct {
	name, resource, params string
}{
	{nameDynamo, "arn:aws:states:::dynamodb:putItem", ddbPutParams},
	{nameSNS, "arn:aws:states:::sns:publish", `{"TopicArn":"` + benchTopic + `","Message.$":"$"}`},
	{nameSDKDynamo, "arn:aws:states:::aws-sdk:dynamodb:putItem", ddbPutParams},
	{"sdk-sns", "arn:aws:states:::aws-sdk:sns:publish", `{"TopicArn":"` + benchTopic + `","Message.$":"$"}`},
	{nameSDKS3, "arn:aws:states:::aws-sdk:s3:putObject", `{"Bucket":"data","Key":"k","Body.$":"$"}`},
}

const (
	ddbPutParams = `{"TableName":"` + tableName + `","Item":{"id":{"S":"1"},"pad":{"S.$":"$.pad"}}}`
	benchTopic   = "arn:aws:sns:us-east-1:000000000000:news"
	// integrationMachine is the express machine each cell runs.
	integrationMachine = "integration"
)

// BenchmarkIntegrationTask runs a machine of one Task state of an integration
// to its end on each call, across the task, input and concurrency axes.
func BenchmarkIntegrationTask(b *testing.B) {
	for _, task := range integrationTasks {
		for _, in := range syncInputs {
			for _, callers := range []int{1, 16} {
				if tooSlowToGate(task.name, len(in.input), callers) {
					continue
				}

				name := fmt.Sprintf("task=%s/input=%s/concurrency=%d", task.name, in.name, callers)
				definition := oneTask(task.resource, task.params)

				b.Run(name, func(b *testing.B) { benchIntegration(b, definition, in.input, callers, statusDone) })
			}
		}
	}
}

// tooSlowToGate reports a cell of task whose input of size bytes, at callers
// simultaneous executions, was measured over 8 ms: a 16 KiB input at 16 for
// the tasks in slowAt16KiB.
func tooSlowToGate(task string, size, callers int) bool {
	return size >= 16<<10 && callers >= 16 && slowAt16KiB[task]
}

// BenchmarkIntegrationFailure runs a machine of one Task state whose call
// fails, so one operation names the failure from the service's error answer
// as botocore and LocalStack do: a json __type (DynamoDB), S3's Error
// document, and the status of an answer to HEAD, which has no body; and the
// optimized sqs:sendMessage to a queue that does not exist, named by
// serviceError alone.
func BenchmarkIntegrationFailure(b *testing.B) {
	tasks := []struct{ name, resource, params string }{
		{"sqs-missing", "arn:aws:states:::sqs:sendMessage", `{"QueueUrl":"` + queueURL + `","MessageBody":"m"}`},
		{nameSDKDynamo, "arn:aws:states:::aws-sdk:dynamodb:putItem", `{"TableName":"none","Item":{"id":{"S":"1"}}}`},
		{nameSDKS3, "arn:aws:states:::aws-sdk:s3:getObject", `{"Bucket":"data","Key":"none"}`},
		{"sdk-s3-head", "arn:aws:states:::aws-sdk:s3:headObject", `{"Bucket":"data","Key":"none"}`},
	}

	for _, task := range tasks {
		for _, callers := range []int{1, 16} {
			name := fmt.Sprintf("task=%s/concurrency=%d", task.name, callers)
			definition := oneTask(task.resource, task.params)

			b.Run(name, func(b *testing.B) { benchIntegration(b, definition, syncInputs[0].input, callers, statusFailed) })
		}
	}
}

// slowAt16KiB are the tasks measured over 8 ms at 16 KiB and 16 executions;
// a task added later runs that cell until it is measured.
var slowAt16KiB = map[string]bool{
	nameDynamo: true, nameSNS: true, nameSDKDynamo: true, "sdk-sns": true, nameSDKS3: true,
}

// benchIntegration runs definition with input from callers simultaneous
// executions on each call; each execution ends with status.
func benchIntegration(b *testing.B, definition, input string, callers int, status string) {
	h := servicesHandler(b, stepfunctions.New(nil))

	serveOnce(b, h, dynamoDBTarget, "dynamodb", "CreateTable", createTable)
	benchRequest(b, h, http.MethodPost, "/", nameSNS,
		url.Values{"Action": {"CreateTopic"}, "Version": {"2010-03-31"}, "Name": {"news"}}.Encode())
	benchRequest(b, h, http.MethodPut, "/data", "s3", "")

	require.NoError(b, send(h, newSink(), opCreate,
		marshal(b, obj{kName: integrationMachine, kDefinition: definition, kRoleArn: role, kType: express})))

	start := obj{kStateMachineArn: arnPrefix + integrationMachine, kInput: input}
	body := marshal(b, start)

	out := serveOnce(b, h, targetSFN, signStates, opStartSync, start)
	require.Equal(b, status, out[kStatus], "%v", out)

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

// benchRequest serves one request signed for signing, a form when the body is
// one, which must answer 200.
func benchRequest(b *testing.B, h http.Handler, method, path, signing, body string) {
	b.Helper()

	req := httptest.NewRequestWithContext(b.Context(), method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/"+signing+
		"/aws4_request, SignedHeaders=host, Signature=x")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(b, http.StatusOK, rec.Code, "%s %s: %s", method, path, rec.Body.String())
}
