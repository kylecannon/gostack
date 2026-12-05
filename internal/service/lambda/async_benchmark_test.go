package lambda_test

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

	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/require"
)

// The event delivery benchmark matrix (docs/standards.md, "Benchmarks"): what
// an Event invocation costs until its record reaches its destination or
// dead-letter queue, what a message sent to a mapped queue costs until the
// function took it and the poller deleted it, and what a DynamoDB put costs
// until the function took its stream record, on the in-process fake of
// lambda-runtime-init, for example
//
//	BenchmarkAsyncDestination/target=topic/payload=64KiB/concurrency=16
//	BenchmarkAsyncFailure/target=dead-letter-queue/payload=1KiB/concurrency=1
//	BenchmarkQueueMapping/queue=fifo/batch=10/payload=1KiB
//	BenchmarkStreamMapping/batch=10/payload=1KiB
//
// Delivery is asynchronous, so as in BenchmarkPutObjectNotified the timer
// runs again after the loop for the one wait until every record arrived, or
// the source queue emptied: ns/op is the whole run, delivery included, per
// iteration. One iteration of BenchmarkAsyncDestination and
// BenchmarkAsyncFailure is concurrency simultaneous Event invocations; one of
// BenchmarkQueueMapping is batch messages sent at once to a queue whose
// mapping takes batch at a time, and one of BenchmarkStreamMapping is batch
// items put at once to a table whose stream mapping takes batch at a time.
//
// The axes with no key keep the names of the first cells: a queue as the
// destination, a standard queue without filters.
//
// Every cell runs. The gate's runners decide which stay (docs/standards.md,
// "Benchmarks"): on an M1 Max the 64 KiB destination cells at concurrency 16
// took 6.1 ms to a queue, 11.2 ms to a topic and 10.0 ms to a function, and
// the 64 KiB mapping cells in batches of 10 come near that; they stay until
// a runner measures them over the limit.

// deliveryPayloads are the payload axis of the delivery benchmarks: an SQS
// message holds at most 256 KiB, and a record wraps its payload.
var deliveryPayloads = benchPayloads[:2]

const (
	// deliveryWait is how long the delivery benchmarks wait for a run's
	// messages.
	deliveryWait = 2 * time.Minute
	// streamBacklog is how many records BenchmarkStreamMapping lets wait
	// undelivered before it puts more. A shard trims its oldest records past
	// stream.MaxBytes, 256 MiB, which is about 4,000 records of 64 KiB, so an
	// unbounded run on a slow runner wrote past the poller and lost records
	// to the trim. 1,024 records of 64 KiB is 64 MiB.
	streamBacklog = 1024
	// pollScaleBench paces the pollers of the mapping benchmarks.
	pollScaleBench = 0.001

	targetTopic          = "topic"
	targetFunction       = "function"
	targetDeadLetter     = "dead-letter-queue"
	targetOnFailureQueue = "on-failure-queue"
	sinkFunction         = "sink"
)

func BenchmarkAsyncDestination(b *testing.B) {
	for _, target := range []string{"", targetTopic, targetFunction} {
		for _, size := range deliveryPayloads {
			for _, workers := range []int{1, 16} {
				name := fmt.Sprintf("payload=%s/concurrency=%d", size.name, workers)
				if target != "" {
					name = "target=" + target + "/" + name
				}

				b.Run(name, func(b *testing.B) {
					benchAsyncDestination(b, target, size.size, workers)
				})
			}
		}
	}
}

// benchAsyncDestination sends each Event invocation's success record to a
// queue, to a topic the queue is subscribed to raw, or to a second function.
func benchAsyncDestination(b *testing.B, target string, size, workers int) {
	fake := newFakeEngine()
	_, c := newMapper(b, fake)

	queueURL, queueARN := c.queue("done")
	destination := queueARN

	switch target {
	case targetTopic:
		destination = topicPrefix + "done"

		c.sns("CreateTopic", url.Values{fieldName: {"done"}})
		c.sns("Subscribe", url.Values{
			"TopicArn": {destination}, "Protocol": {"sqs"}, "Endpoint": {queueARN},
			"Attributes.entry.1.key": {"RawMessageDelivery"}, "Attributes.entry.1.value": {"true"},
		})
	case targetFunction:
		destination = arnPrefix + sinkFunction

		c.create(sinkFunction, zipOf(b, "x"), nil)
		c.active(sinkFunction)
	default:
	}

	c.ok(http.StatusOK, http.MethodPut, invokeConfigPath,
		obj{fieldDestinationConfig: obj{fieldOnSuccess: obj{fieldDestination: destination}}})

	payload := `{"pad":"` + strings.Repeat("x", size) + `"}`
	invoke := func(int) error {
		return invokeOnce(c.url+functionsPath+"/"+mappedFunction+"/invocations", payload, kindEvent, "")
	}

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

	if target == targetFunction {
		// Each invocation ends twice: the function, then the sink.
		c.finished(fake, 2*sent)
	} else {
		c.holds(queueURL, sent)
	}

	b.StopTimer()
}

func BenchmarkAsyncFailure(b *testing.B) {
	for _, target := range []string{targetDeadLetter, targetOnFailureQueue} {
		for _, size := range deliveryPayloads {
			for _, workers := range []int{1, 16} {
				b.Run(fmt.Sprintf("target=%s/payload=%s/concurrency=%d", target, size.name, workers), func(b *testing.B) {
					benchAsyncFailure(b, target, size.size, workers)
				})
			}
		}
	}
}

// benchAsyncFailure fails each Event invocation, without retries, and sends
// it to the function's dead-letter queue or its on-failure destination.
func benchAsyncFailure(b *testing.B, target string, size, workers int) {
	_, c := newMapper(b, newFakeEngine())

	queueURL, queueARN := c.queue("failed")

	if target == targetDeadLetter {
		c.deadLetterTo(queueARN)
	} else {
		c.ok(http.StatusOK, http.MethodPut, invokeConfigPath, obj{
			fieldMaxRetries: 0, fieldDestinationConfig: obj{fieldOnFailure: obj{fieldDestination: queueARN}},
		})
	}

	payload := `{"fail":true,"pad":"` + strings.Repeat("x", size) + `"}`
	invoke := func(int) error {
		return invokeOnce(c.url+functionsPath+"/"+mappedFunction+"/invocations", payload, kindEvent, "")
	}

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

// queueCell is one cell of BenchmarkQueueMapping: a FIFO queue or a standard
// one, and a filter that every message matches or none does, or no filter.
type queueCell struct {
	fifo   bool
	filter string
}

func (q queueCell) name(batch int, payload string) string {
	name := fmt.Sprintf("batch=%d/payload=%s", batch, payload)
	if q.filter != "" {
		name = "filter=" + q.filter + "/" + name
	}

	if q.fifo {
		name = "queue=fifo/" + name
	}

	return name
}

func BenchmarkQueueMapping(b *testing.B) {
	cells := []queueCell{{}, {fifo: true}, {filter: "match"}, {filter: "miss"}}

	for _, cell := range cells {
		for _, batch := range []int{1, 10} {
			for _, size := range deliveryPayloads {
				b.Run(cell.name(batch, size.name), func(b *testing.B) {
					benchQueueMapping(b, cell, batch, size.size)
				})
			}
		}
	}
}

func benchQueueMapping(b *testing.B, cell queueCell, batch, size int) {
	p, c := newMapper(b, newFakeEngine())

	// LocalStack's poller waits a second after every poll. At a thousandth
	// of that the cell times gostack's side of a batch, not the wait.
	lambda.SetPollScale(p, pollScaleBench)

	name, attributes := "source", obj{}
	if cell.fifo {
		name, attributes = "source.fifo", obj{"FifoQueue": "true"}
	}

	status, created := c.aws("sqs", "AmazonSQS.CreateQueue", obj{fieldQueueName: name, "Attributes": attributes})
	require.Equal(b, http.StatusOK, status, created)

	queueURL, _ := created[fieldQueueURL].(string)
	mapping := obj{
		"FunctionName": mappedFunction, fieldEventSourceARN: "arn:aws:sqs:us-east-1:000000000000:" + name,
		fieldBatchSize: batch,
	}

	body := strings.Repeat("x", size)

	if cell.filter != "" {
		mapping[fieldFilterCriteria] = keepFilter()
		body = `{"keep":` + strconv.FormatBool(cell.filter == "match") + `,"pad":"` + body + `"}`
	}

	mapped := c.mapping(mapping)
	uuid, _ := mapped["UUID"].(string)
	c.waitState(uuid, "Enabled")

	send := standardSends(b, queueURL, body)
	if cell.fifo {
		send = fifoSends(b, queueURL, body)
	}

	base := c.url

	b.SetBytes(int64(size * batch))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(batch, func(worker int) error { return awsOnce(base, "sqs", "AmazonSQS.SendMessage", send(worker)) })
		if err != nil {
			b.Fatal(err)
		}
	}

	b.StartTimer()
	c.drainedWithin(queueURL, deliveryWait)
	b.StopTimer()
}

// standardSends is the SendMessage body of each send to a standard queue,
// the same one each time.
func standardSends(b *testing.B, queueURL, body string) func(worker int) []byte {
	b.Helper()

	raw := sendBody(b, queueURL, body)

	return func(int) []byte { return raw }
}

// fifoSends is the SendMessage body of each send to a FIFO queue: one in the
// worker's own group, with a deduplication ID of its own.
func fifoSends(b *testing.B, queueURL, body string) func(worker int) []byte {
	b.Helper()

	raw := sendBody(b, queueURL, body)

	var sent atomic.Int64

	return func(worker int) []byte {
		n := sent.Add(1)

		return append(fmt.Appendf(nil, `{"MessageGroupId":"g%d","MessageDeduplicationId":"d%d",`, worker, n), raw[1:]...)
	}
}

// sendBody is a SendMessage of body to the queue.
func sendBody(b *testing.B, queueURL, body string) []byte {
	b.Helper()

	raw, err := json.Marshal(obj{fieldQueueURL: queueURL, "MessageBody": body})
	require.NoError(b, err)

	return raw
}

func BenchmarkStreamMapping(b *testing.B) {
	for _, batch := range []int{1, 10} {
		for _, size := range deliveryPayloads {
			b.Run(fmt.Sprintf("batch=%d/payload=%s", batch, size.name), func(b *testing.B) {
				benchStreamMapping(b, batch, size.size)
			})
		}
	}
}

func benchStreamMapping(b *testing.B, batch, size int) {
	fake := newFakeEngine()
	p, c := newMapper(b, fake)

	lambda.SetPollScale(p, pollScaleBench)

	c.mapFunction(c.streamTable(), obj{fieldStartingPosition: "TRIM_HORIZON", fieldBatchSize: batch})

	pad := strings.Repeat("x", size)
	base := c.url

	var put atomic.Int64

	b.SetBytes(int64(size * batch))
	b.ReportAllocs()

	for b.Loop() {
		c.backlogUnder(fake, &put, streamBacklog)

		err := fanOut(batch, func(int) error {
			item := `{"TableName":"` + streamedTable + `","Item":{"id":{"S":"` + strconv.FormatInt(put.Add(1), 10) +
				`"},"pad":{"S":"` + pad + `"}}}`

			return awsOnce(base, "dynamodb", "DynamoDB_20120810.PutItem", []byte(item))
		})
		if err != nil {
			b.Fatal(err)
		}
	}

	b.StartTimer()
	c.recordsDelivered(fake, put.Load())
	b.StopTimer()
}

// awsOnce is a json protocol call to target through the gateway at base,
// signed for signing, over the kept-alive loopback client, so a run reuses
// its connections.
func awsOnce(base, signing, target string, body []byte) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, base+"/", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build the call: %w", err)
	}

	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	req.Header.Set("X-Amz-Target", target)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/"+signing+
		"/aws4_request, SignedHeaders=host, Signature=x")

	resp, err := loopback.Do(req)
	if err != nil {
		return fmt.Errorf("call %s: %w", target, err)
	}

	defer func() { _ = resp.Body.Close() }()

	_, err = io.Copy(io.Discard, resp.Body)
	if err != nil {
		return fmt.Errorf("read the answer: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %d", target, resp.StatusCode)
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

// finished waits until fake's functions finished want invocations.
func (c *client) finished(fake *fakeEngine, want int) {
	c.t.Helper()

	deadline := time.Now().Add(deliveryWait)

	for fake.finished.Load() < int64(want) {
		if time.Now().After(deadline) {
			c.t.Fatalf("%d of %d invocations finished", fake.finished.Load(), want)
		}

		time.Sleep(time.Millisecond)
	}
}

// backlogUnder waits until fewer than most of the records put are still to
// be delivered to fake's functions.
func (c *client) backlogUnder(fake *fakeEngine, put *atomic.Int64, most int64) {
	c.t.Helper()

	deadline := time.Now().Add(deliveryWait)

	for put.Load()-fake.records.Load() >= most {
		if time.Now().After(deadline) {
			c.t.Fatalf("%d of %d records delivered", fake.records.Load(), put.Load())
		}

		time.Sleep(time.Millisecond)
	}
}

// recordsDelivered waits until fake's functions finished invocations that
// carried want records.
func (c *client) recordsDelivered(fake *fakeEngine, want int64) {
	c.t.Helper()

	deadline := time.Now().Add(deliveryWait)

	for fake.records.Load() < want {
		if time.Now().After(deadline) {
			c.t.Fatalf("%d of %d records delivered", fake.records.Load(), want)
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
