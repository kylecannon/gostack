package s3_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/request"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/kylecannon/gostack/internal/service/sns"
	"github.com/stretchr/testify/require"
)

// The notification benchmark matrix (docs/standards.md, "Benchmarks"): a
// PutObject whose event is delivered to a queue, published to a topic the
// queue is subscribed to, or sent to a function as an Event invocation, across
// the payload axis and at concurrency 1 and 16, for example
//
//	BenchmarkPutObjectNotified/target=topic-raw/payload=1KiB/concurrency=16
//
// The targets are the queue itself, a topic whose subscription takes the message
// raw (topic-raw), and a topic whose subscription is left at its default, so
// that SNS signs an envelope for each message (topic-envelope, about a
// millisecond of the topic's lane per event). A function target ends at
// Lambda's front door: a stub in Lambda's place in the gateway counts each
// Invoke and answers 202, as Lambda does once it queued the event, so the cell
// times S3's side of the delivery and Lambda's async benchmarks time the rest.
//
// One iteration is the PUTs of every worker at once. Delivery is asynchronous,
// so the events a run raised and has not delivered are part of its cost: the
// timer runs again after the loop for the one wait until the queue holds every
// event, and ns/op is the whole run, delivery included, per iteration. Waiting
// in each iteration put a GetQueueAttributes round trip and a timer in the
// timed loop, and hid the delivery behind them. The queue is not read: it holds
// every event of the run.

const (
	notifiedTargetQueue         = "queue"
	notifiedTargetTopicRaw      = "topic-raw"
	notifiedTargetTopicEnvelope = "topic-envelope"
	notifiedTargetFunction      = "function"
	notifiedPollInterval        = time.Millisecond
	// notifiedStall is how long the queue's depth may stand still before the
	// wait gives up: a backlog takes as long as it takes, a delivery that has
	// stopped does not.
	notifiedStall = 30 * time.Second

	benchScope      = "AWS4-HMAC-SHA256 Credential=test/20250101/us-east-1/"
	benchScopeEnd   = "/aws4_request, SignedHeaders=host, Signature=0"
	benchSkipHeader = "X-Amz-Skip-Destination-Validation"
)

// postTo sends one request to svc, which is how the gateway tells whose it
// is, and returns the answer's body, requiring a 200. A non-empty target is the
// X-Amz-Target of a json call.
func (s *objectBenchServer) postTo(b *testing.B, svc, contentType, target string, body []byte) []byte {
	b.Helper()

	req, err := http.NewRequestWithContext(b.Context(), http.MethodPost, s.url+"/", bytes.NewReader(body))
	require.NoError(b, err)

	req.Header.Set("Authorization", benchScope+svc+benchScopeEnd)
	req.Header.Set("Content-Type", contentType)

	if target != "" {
		req.Header.Set("X-Amz-Target", target)
	}

	resp, err := s.client.Do(req)
	require.NoError(b, err)

	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(resp.Body)
	require.NoError(b, err)
	require.Equal(b, http.StatusOK, resp.StatusCode, string(data))

	return data
}

func (s *objectBenchServer) sqsCall(b *testing.B, operation string, params map[string]any) map[string]any {
	b.Helper()

	encoded, err := json.Marshal(params)
	require.NoError(b, err)

	var out map[string]any

	data := s.postTo(b, "sqs", "application/x-amz-json-1.0", "AmazonSQS."+operation, encoded)
	if len(data) > 0 {
		require.NoError(b, json.Unmarshal(data, &out), string(data))
	}

	return out
}

func (s *objectBenchServer) snsCall(b *testing.B, form url.Values) {
	b.Helper()

	s.postTo(b, "sns", "application/x-www-form-urlencoded", "", []byte(form.Encode()))
}

// queueDepth is the number of messages on the queue.
func (s *objectBenchServer) queueDepth(b *testing.B) int {
	b.Helper()

	out := s.sqsCall(b, "GetQueueAttributes", map[string]any{
		fieldQueueURL: queueURL, "AttributeNames": []string{"ApproximateNumberOfMessages"},
	})

	attrs, _ := out["Attributes"].(map[string]any)
	text, _ := attrs["ApproximateNumberOfMessages"].(string)

	depth, err := strconv.Atoi(text)
	require.NoError(b, err, out)

	return depth
}

// notifiedServer serves S3, SQS, SNS and a Lambda stub, with the bucket's
// notifications going to target: the queue itself, a topic the queue is
// subscribed to with raw delivery or with the default one, an envelope, or a
// function. It returns how many events the target holds.
func notifiedServer(b *testing.B, target string) (*objectBenchServer, func(*testing.B) int) {
	b.Helper()

	var invoked atomic.Int64

	_, serverURL := serveNotifyGateway(b, nil, sns.New(nil, nil), lambdaStub(b, &invoked))

	transport := &http.Transport{MaxIdleConnsPerHost: 64}
	b.Cleanup(transport.CloseIdleConnections)

	s := &objectBenchServer{url: serverURL, client: &http.Client{Transport: transport}}

	status, err := s.call(b.Context(), http.MethodPut, "/bucket", nil)
	require.NoError(b, err)
	require.Equal(b, http.StatusOK, status)

	s.sqsCall(b, "CreateQueue", map[string]any{fieldQueueName: notifyQueue})

	config := `<NotificationConfiguration><QueueConfiguration><Queue>` + notifyARN + `</Queue>` + createdEvents +
		`</QueueConfiguration></NotificationConfiguration>`

	if target != notifiedTargetQueue {
		var attrs url.Values

		if target == notifiedTargetTopicRaw {
			attrs = rawDelivery
		}

		s.snsCall(b, snsForm("CreateTopic", url.Values{fieldTopicName: {notifyTopic}}))
		s.snsCall(b, subscribeForm(attrs))

		config = topicConfig(notifyTopicARN, "")
	}

	held := s.queueDepth

	if target == notifiedTargetFunction {
		config = lambdaConfig(lambdaFunctionARN + "notified")
		held = func(*testing.B) int { return int(invoked.Load()) }
	}

	// The configuration is put without the destination check, so no test event
	// is on the queue to throw its depth off.
	req, err := http.NewRequestWithContext(b.Context(), http.MethodPut, s.url+"/bucket?notification",
		strings.NewReader(config))
	require.NoError(b, err)

	req.Header.Set("Authorization", benchAuth)
	req.Header.Set(benchSkipHeader, valueTrue)

	resp, err := s.client.Do(req)
	require.NoError(b, err)
	require.NoError(b, resp.Body.Close())
	require.Equal(b, http.StatusOK, resp.StatusCode)

	return s, held
}

// lambdaStub is Lambda's registration with its calls answered by a stub that
// counts each one in invoked and answers 202, as Lambda answers an Event
// invocation it queued.
func lambdaStub(b *testing.B, invoked *atomic.Int64) service.Registration {
	b.Helper()

	functions := lambda.New(func() lambda.Settings { return lambda.Settings{} }, func(string) {})
	b.Cleanup(func() { functions.Close(context.WithoutCancel(b.Context())) })

	reg := functions.Registration()
	reg.Serve = func(w http.ResponseWriter, rc *request.Context) {
		_, _ = io.Copy(io.Discard, rc.Request.Body)

		rc.Operation = "Invoke"

		invoked.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}

	return reg
}

// notifiedTooSlowToGate is tooSlowToGate for PutObjectNotified, and it leaves
// out the 16 workers of the envelope too: they took 21.1 ms at 1KiB and 27.1 ms
// at 256KiB, the slowest of three runs (docs/standards.md, "Benchmarks"),
// against 1.0 and 2.0 ms at one worker. Raw to a topic at 16 workers stays
// (3.6 ms at 1KiB).
func notifiedTooSlowToGate(target string, payload benchPayload, workers int) bool {
	return tooSlowToGate(payload, workers, writeBudget) || (target == notifiedTargetTopicEnvelope && workers > 1)
}

func BenchmarkPutObjectNotified(b *testing.B) {
	targets := []string{notifiedTargetQueue, notifiedTargetTopicRaw, notifiedTargetTopicEnvelope, notifiedTargetFunction}

	for _, target := range targets {
		for _, payload := range benchPayloads[:2] {
			for _, workers := range benchConcurrency {
				if notifiedTooSlowToGate(target, payload, workers) {
					continue
				}

				name := fmt.Sprintf("target=%s/payload=%s/concurrency=%d", target, payload.name, workers)

				b.Run(name, func(b *testing.B) {
					s, held := notifiedServer(b, target)
					body := bytes.Repeat([]byte("x"), payload.size)

					b.SetBytes(int64(payload.size * workers))
					b.ReportAllocs()

					delivered := 0

					for b.Loop() {
						err := fanOut(workers, func(worker int) error {
							status, err := s.call(b.Context(), http.MethodPut, fmt.Sprintf("/bucket/key-%d", worker), body)
							if err == nil && status != http.StatusOK {
								err = fmt.Errorf("PUT answered %d", status)
							}

							return err
						})
						require.NoError(b, err)

						delivered += workers
					}

					// Loop stopped the timer. The wait for the last event is part of the
					// run, and the only one: the loop itself polls nothing.
					b.StartTimer()
					waitForDepth(b, held, delivered)
				})
			}
		}
	}
}

// waitForDepth polls the target until it holds want events, and fails when
// what it holds has not moved for notifiedStall.
func waitForDepth(b *testing.B, held func(*testing.B) int, want int) {
	b.Helper()

	last, movedAt := -1, time.Now()

	for {
		depth := held(b)
		if depth >= want {
			return
		}

		if depth != last {
			last, movedAt = depth, time.Now()
		}

		if time.Since(movedAt) > notifiedStall {
			require.FailNow(b, "events did not reach the target", "want %d, have %d", want, depth)
		}

		time.Sleep(notifiedPollInterval)
	}
}
