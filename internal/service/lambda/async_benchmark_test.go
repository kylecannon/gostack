package lambda_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/service/lambda"
)

// The event delivery benchmark matrix (docs/standards.md, "Benchmarks"):
// what an Event invocation costs until its record reaches an on-success
// destination queue, and what a message sent to a mapped queue costs until
// the function took it and the poller deleted it, on the in-process fake of
// lambda-runtime-init, for example
//
//	BenchmarkAsyncDestination/payload=64KiB/concurrency=16
//	BenchmarkQueueMapping/batch=10/payload=1KiB
//
// Delivery is asynchronous, so as in BenchmarkPutObjectNotified the timer
// runs again after the loop for the one wait until every record arrived, or
// the source queue emptied: ns/op is the whole run, delivery included, per
// iteration. One iteration of BenchmarkAsyncDestination is concurrency
// simultaneous Event invocations; one of BenchmarkQueueMapping is batch
// messages sent at once to a queue whose mapping takes batch at a time.
//
// Cells left out, by the 8 ms limit of docs/standards.md: 64 KiB at
// concurrency 16 (6 ms on an M1 Max, which a 4 CPU runner exceeds) and 64 KiB
// in batches of 10 (10 ms). The 64 KiB cells at concurrency 1 and batch 1
// cover the payload axis.

// deliveryPayloads are the payload axis of the delivery benchmarks: an SQS
// message holds at most 256 KiB, and a record wraps its payload.
var deliveryPayloads = benchPayloads[:2]

// deliveryWait is how long the delivery benchmarks wait for a run's
// messages.
const deliveryWait = 2 * time.Minute

// pollScaleBench paces BenchmarkQueueMapping's poller.
const pollScaleBench = 0.001

func BenchmarkAsyncDestination(b *testing.B) {
	for _, size := range deliveryPayloads {
		for _, workers := range []int{1, 16} {
			if size.size > 1<<10 && workers > 1 {
				continue
			}

			b.Run(fmt.Sprintf("payload=%s/concurrency=%d", size.name, workers), func(b *testing.B) {
				benchAsyncDestination(b, size.size, workers)
			})
		}
	}
}

func benchAsyncDestination(b *testing.B, size, workers int) {
	_, c := newMapper(b, newFakeEngine())

	queueURL, queueARN := c.queue("done")
	c.ok(http.StatusOK, http.MethodPut, invokeConfigPath,
		obj{fieldDestinationConfig: obj{fieldOnSuccess: obj{fieldDestination: queueARN}}})

	payload := `{"pad":"` + strings.Repeat("x", size) + `"}`
	url := c.url + functionsPath + "/" + mappedFunction + "/invocations"
	invoke := func(int) error { return invokeOnce(url, payload, kindEvent, "") }

	sent := 0

	b.SetBytes(int64(len(payload) * workers))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(workers, invoke)
		if err != nil {
			b.Fatal(err)
		}

		sent += workers
	}

	b.StartTimer()
	c.holds(queueURL, sent)
	b.StopTimer()
}

func BenchmarkQueueMapping(b *testing.B) {
	for _, batch := range []int{1, 10} {
		for _, size := range deliveryPayloads {
			if size.size > 1<<10 && batch > 1 {
				continue
			}

			b.Run(fmt.Sprintf("batch=%d/payload=%s", batch, size.name), func(b *testing.B) {
				benchQueueMapping(b, batch, size.size)
			})
		}
	}
}

func benchQueueMapping(b *testing.B, batch, size int) {
	p, c := newMapper(b, newFakeEngine())

	// LocalStack's poller waits a second after every poll. At a thousandth
	// of that the cell times gostack's side of a batch, not the wait.
	lambda.SetPollScale(p, pollScaleBench)

	queueURL, queueARN := c.queue("source")
	mapped := c.mapping(obj{
		"FunctionName": mappedFunction, fieldEventSourceARN: queueARN, fieldBatchSize: batch,
	})
	uuid, _ := mapped["UUID"].(string)
	c.waitState(uuid, "Enabled")

	raw, err := json.Marshal(obj{fieldQueueURL: queueURL, "MessageBody": strings.Repeat("x", size)})
	if err != nil {
		b.Fatal(err)
	}

	send := func(int) error { return sendOnce(c.url, raw) }

	b.SetBytes(int64(size * batch))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(batch, send)
		if err != nil {
			b.Fatal(err)
		}
	}

	b.StartTimer()
	c.drainedWithin(queueURL, deliveryWait)
	b.StopTimer()
}

// sendOnce is an SQS SendMessage of body through the gateway at url, over
// the kept-alive loopback client, so a run reuses its connections.
func sendOnce(url string, body []byte) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url+"/", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build the send: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	req.Header.Set("X-Amz-Target", "AmazonSQS.SendMessage")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/sqs/aws4_request, "+
		"SignedHeaders=host, Signature=x")

	resp, err := loopback.Do(req)
	if err != nil {
		return fmt.Errorf("send: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	_, err = io.Copy(io.Discard, resp.Body)
	if err != nil {
		return fmt.Errorf("read the answer: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("SendMessage answered %d", resp.StatusCode)
	}

	return nil
}

// holds waits until the queue holds want messages.
func (c *client) holds(queueURL string, want int) {
	c.t.Helper()

	deadline := time.Now().Add(deliveryWait)

	for {
		visible, inFlight := c.counts(queueURL)
		if visible+inFlight >= want {
			return
		}

		if time.Now().After(deadline) {
			c.t.Fatalf("the queue holds %d of %d records", visible+inFlight, want)
		}

		time.Sleep(time.Millisecond)
	}
}

// drainedWithin waits up to wait until the queue holds no message.
func (c *client) drainedWithin(queueURL string, wait time.Duration) {
	c.t.Helper()

	deadline := time.Now().Add(wait)

	for {
		visible, inFlight := c.counts(queueURL)
		if visible == 0 && inFlight == 0 {
			return
		}

		if time.Now().After(deadline) {
			c.t.Fatalf("the queue still holds %d messages, %d in flight", visible, inFlight)
		}

		time.Sleep(time.Millisecond)
	}
}
