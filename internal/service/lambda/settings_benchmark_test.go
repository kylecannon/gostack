package lambda_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/kylecannon/gostack/internal/service/sqs"
	"github.com/stretchr/testify/require"
)

// The benchmark matrix of the operations around a function's invocation
// (docs/standards.md, "Benchmarks"): event source mappings, event invoke
// configs, reserved concurrency and resource policies, each through the real
// gateway handler, each caller on its own function, for example
//
//	BenchmarkFunctionSettings/persist=on/op=PutFunctionConcurrency/concurrency=16
//
// The changes run with persistence off and then on; the reads never mark
// Lambda dirty and carry no persistence axis. An operation that cannot repeat
// on the same function runs with the one that undoes it, and the op names
// both: an iteration of CreateEventSourceMapping+Delete creates a mapping and
// deletes it, so the cell does not grow the mappings its duplicate check
// reads. Every mapping is created disabled and no poller runs; a mapping's
// source is checked through internal/inproc against SQS, served beside
// Lambda.

const sourceQueue = "arn:aws:sqs:us-east-1:000000000000:"

// settingsOp is one operation of BenchmarkFunctionSettings: its calls, in
// order, for the caller worker, whose mapping is uuid.
type settingsOp struct {
	name   string
	change bool
	calls  []settingsCall
}

type settingsCall struct {
	method string
	path   func(fn, uuid string) string
	body   []byte
	want   int
}

func invokeConfigOf(fn, _ string) string {
	return "/2019-09-25/functions/" + fn + "/event-invoke-config"
}

func concurrencyOf(fn, _ string) string { return "/2017-10-31/functions/" + fn + "/concurrency" }

func policyOf(fn, _ string) string { return functionsPath + "/" + fn + "/policy" }

func mappingOf(_, uuid string) string { return mappingsPath + uuid }

var settingsOps = []settingsOp{
	{"CreateEventSourceMapping+Delete", true, []settingsCall{
		{http.MethodPost, nil, nil, http.StatusAccepted},
		{http.MethodDelete, mappingOf, nil, http.StatusAccepted},
	}},
	{"UpdateEventSourceMapping", true, []settingsCall{
		{http.MethodPut, mappingOf, []byte(`{"BatchSize":5}`), http.StatusAccepted},
	}},
	{"PutFunctionEventInvokeConfig", true, []settingsCall{
		{http.MethodPut, invokeConfigOf, []byte(`{"MaximumRetryAttempts":1,"MaximumEventAgeInSeconds":3600}`), http.StatusOK},
	}},
	{"UpdateFunctionEventInvokeConfig", true, []settingsCall{
		{http.MethodPost, invokeConfigOf, []byte(`{"MaximumRetryAttempts":0}`), http.StatusOK},
	}},
	{"PutFunctionEventInvokeConfig+Delete", true, []settingsCall{
		{http.MethodPut, invokeConfigOf, []byte(`{"MaximumRetryAttempts":1}`), http.StatusOK},
		{http.MethodDelete, invokeConfigOf, nil, http.StatusNoContent},
	}},
	{"PutFunctionConcurrency", true, []settingsCall{
		{http.MethodPut, concurrencyOf, []byte(`{"ReservedConcurrentExecutions":2}`), http.StatusOK},
	}},
	{"PutFunctionConcurrency+Delete", true, []settingsCall{
		{http.MethodPut, concurrencyOf, []byte(`{"ReservedConcurrentExecutions":2}`), http.StatusOK},
		{http.MethodDelete, concurrencyOf, nil, http.StatusNoContent},
	}},
	{"AddPermission+Remove", true, []settingsCall{
		{
			http.MethodPost, policyOf,
			[]byte(`{"StatementId":"s3","Action":"lambda:InvokeFunction","Principal":"s3.amazonaws.com"}`),
			http.StatusCreated,
		},
		{http.MethodDelete, func(fn, _ string) string { return policyOf(fn, "") + "/s3" }, nil, http.StatusNoContent},
	}},
	{"GetEventSourceMapping", false, []settingsCall{{http.MethodGet, mappingOf, nil, http.StatusOK}}},
	{"ListEventSourceMappings", false, []settingsCall{{
		http.MethodGet, func(fn, _ string) string { return mappingsPath + "?FunctionName=" + fn }, nil, http.StatusOK,
	}}},
	{"GetFunctionEventInvokeConfig", false, []settingsCall{{http.MethodGet, invokeConfigOf, nil, http.StatusOK}}},
	{"ListFunctionEventInvokeConfigs", false, []settingsCall{{
		http.MethodGet, func(fn, _ string) string { return invokeConfigOf(fn, "") + "/list" }, nil, http.StatusOK,
	}}},
	{"GetFunctionConcurrency", false, []settingsCall{{
		http.MethodGet, func(fn, _ string) string { return "/2019-09-30/functions/" + fn + "/concurrency" }, nil,
		http.StatusOK,
	}}},
	{"GetPolicy", false, []settingsCall{{http.MethodGet, policyOf, nil, http.StatusOK}}},
}

func BenchmarkFunctionSettings(b *testing.B) {
	for _, op := range settingsOps {
		for _, persisted := range []bool{false, true} {
			if persisted && !op.change {
				continue
			}

			for _, workers := range []int{1, 16} {
				b.Run(cellName(persisted, fmt.Sprintf("op=%s/concurrency=%d", op.name, workers)), func(b *testing.B) {
					benchSettings(b, op, persisted, workers)
				})
			}
		}
	}
}

func benchSettings(b *testing.B, op settingsOp, persisted bool, workers int) {
	l := newBenchLambdaWith(b, persisted, sqs.New(nil, func(string) {}).Registration())
	l.sqs(b, "CreateQueue", obj{fieldQueueName: "source"})
	l.sqs(b, "CreateQueue", obj{fieldQueueName: "other"})

	code := benchZip(b, 1<<10)
	uuids := make([]string, workers)
	creates := make([][]byte, workers)
	sinks := make([]*sink, workers)

	for worker := range workers {
		fn := workerName(worker)
		l.must(b, http.MethodPost, functionsPath, zipBody(fn, code), http.StatusCreated)

		uuids[worker] = l.createMapping(b, fn, "source")
		creates[worker] = mappingBody(b, fn, "other")
		sinks[worker] = newSink()

		l.must(b, http.MethodPut, invokeConfigOf(fn, ""), obj{fieldMaxRetries: 1}, http.StatusOK)
		l.must(b, http.MethodPut, concurrencyOf(fn, ""), obj{fieldReservedConcurrency: 1}, http.StatusOK)
		l.must(b, http.MethodPost, policyOf(fn, ""), permission("keep", "sns.amazonaws.com"), http.StatusCreated)
	}

	lambda.SettleAll(l.p)

	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(workers, func(worker int) error {
			fn, uuid := workerName(worker), uuids[worker]

			for _, call := range op.calls {
				if call.path == nil {
					created, err := l.created(creates[worker])
					if err != nil {
						return err
					}

					uuid = created

					continue
				}

				err := l.send(sinks[worker], call.method, call.path(fn, uuid), call.body, call.want)
				if err != nil {
					return err
				}
			}

			return nil
		})
		require.NoError(b, err)
	}
}

// mappingBody is the CreateEventSourceMapping of a disabled mapping of fn to
// the queue named queue.
func mappingBody(b *testing.B, fn, queue string) []byte {
	b.Helper()

	raw, err := json.Marshal(obj{fieldFunctionName: fn, fieldEventSourceARN: sourceQueue + queue, fieldEnabled: false})
	require.NoError(b, err)

	return raw
}

// createMapping creates a disabled mapping of fn to the queue named queue and
// returns its UUID.
func (l *benchLambda) createMapping(b *testing.B, fn, queue string) string {
	b.Helper()

	uuid, err := l.created(mappingBody(b, fn, queue))
	require.NoError(b, err)

	return uuid
}

// created sends the CreateEventSourceMapping body and returns the mapping's
// UUID.
func (l *benchLambda) created(body []byte) (string, error) {
	rec := httptest.NewRecorder()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		"http://localhost:4566"+mappingsPath[:len(mappingsPath)-1], bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("build the create: %w", err)
	}

	req.Header = lambdaHeader()
	l.h.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		return "", fmt.Errorf("CreateEventSourceMapping answered %d: %s", rec.Code, rec.Body.String())
	}

	var out struct {
		UUID string `json:"UUID"`
	}

	err = json.Unmarshal(rec.Body.Bytes(), &out)
	if err != nil {
		return "", fmt.Errorf("decode the mapping: %w", err)
	}

	return out.UUID, nil
}

// sqs sends an SQS json protocol call through the gateway and requires a 200.
func (l *benchLambda) sqs(b *testing.B, operation string, body obj) {
	b.Helper()

	raw, err := json.Marshal(body)
	require.NoError(b, err)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://localhost:4566/",
		bytes.NewReader(raw))
	require.NoError(b, err)

	req.Header = http.Header{
		"Authorization": {"AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/sqs/aws4_request, " +
			"SignedHeaders=host, Signature=x"},
		"Content-Type": {"application/x-amz-json-1.0"}, "X-Amz-Target": {"AmazonSQS." + operation},
	}

	rec := httptest.NewRecorder()
	l.h.ServeHTTP(rec, req)
	require.Equal(b, http.StatusOK, rec.Code, rec.Body.String())
}
