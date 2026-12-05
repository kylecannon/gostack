package lambda

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"time"
)

// How an asynchronous invocation is retried, as LocalStack's event manager
// does: twice after the function fails, unless its configuration says
// otherwise, for as long as the event is younger than six hours; and after
// Lambda itself fails, without counting, waiting twice as long each time up
// to five minutes.
const (
	asyncRetries      = 2
	asyncMaxAge       = 6 * time.Hour
	systemRetryMax    = 5 * time.Minute
	systemRetryGrowth = 2
)

// The conditions an invocation record's requestContext names.
const (
	conditionSuccess          = "Success"
	conditionRetriesExhausted = "RetriesExhausted"
	conditionEventAgeExceeded = "EventAgeExceeded"
	conditionZeroReserved     = "ZeroReservedConcurrency"
)

// asyncEvent is an asynchronous invocation: the function as it was invoked,
// its payload, and how often it has been tried.
type asyncEvent struct {
	t          target
	payload    []byte
	requestID  string
	invokedAt  time.Time
	retries    int
	systemRuns int
	// trace is the caller's trace header as LocalStack queues it, which
	// every try runs with.
	trace trace
}

// enqueue runs an asynchronous invocation on a goroutine that Close waits
// for, and reports whether it could.
func (p *Provider) enqueue(ev *asyncEvent) bool {
	return p.envs.goTracked(func() { p.attempt(ev) })
}

// retry runs the invocation again after delay, unless Close runs first.
func (p *Provider) retry(ev *asyncEvent, delay time.Duration) {
	p.later.arm(delay, func() { p.enqueue(ev) })
}

// attempt runs one try of an asynchronous invocation, as LocalStack's
// Poller.handle_message does: a success goes to the on-success destination;
// a failure is tried again until its retries or its age run out, then goes
// to the on-failure destination and the version's dead-letter queue. An
// invocation of a function that is gone is dropped.
func (p *Provider) attempt(ev *asyncEvent) {
	ctx := context.Background()

	spec, invokedARN, err := p.specOf(ev.t)
	if err != nil || spec.code == nil {
		return
	}

	if p.reservedNone(ev.t) {
		ic, dlq := p.invokeSettings(ev.t, spec.qualifier)
		p.failed(ctx, &attempted{ev: ev, spec: spec, config: ic}, dlq, conditionZeroReserved)

		return
	}

	var r result

	eng, h, err := p.engineAndHost(ctx)
	if err == nil {
		r, err = p.run(ctx, &invocationRun{
			spec: spec, eng: eng, host: h, payload: ev.payload, invokedARN: invokedARN, requestID: ev.requestID,
			trace: ev.trace,
		})
	}

	ic, dlq := p.invokeSettings(ev.t, spec.qualifier)
	done := &attempted{ev: ev, spec: spec, config: ic, payload: r.payload}

	switch {
	case errors.Is(err, errShutdown):
	case err != nil:
		if !p.timeForRetry(ev, ic) {
			p.failed(ctx, done, dlq, conditionEventAgeExceeded)

			return
		}

		delay := min(systemRetryMax, time.Duration(math.Pow(systemRetryGrowth, float64(ev.systemRuns)))*time.Second)
		ev.systemRuns++

		slog.Debug("Lambda could not run an asynchronous invocation", "function", invokedARN, "error", err)
		p.retry(ev, delay)
	case !r.failed:
		p.toDestination(ctx, done, conditionSuccess)
	case ev.retries >= maxRetries(ic):
		p.failed(ctx, done, dlq, conditionRetriesExhausted)
	case !p.timeForRetry(ev, ic):
		p.failed(ctx, done, dlq, conditionEventAgeExceeded)
	default:
		ev.retries++
		ev.systemRuns = 0

		p.retry(ev, time.Duration(ev.retries)*p.settings().RetryBaseDelay)
	}
}

// maxRetries is MaximumRetryAttempts, 2 when the configuration sets none.
func maxRetries(ic *invokeConfig) int {
	if ic == nil || ic.MaxRetries == nil {
		return asyncRetries
	}

	return int(*ic.MaxRetries)
}

// timeForRetry reports whether the event is young enough for its next retry
// to start before it reaches its maximum age, as has_enough_time_for_retry
// does.
func (p *Provider) timeForRetry(ev *asyncEvent, ic *invokeConfig) bool {
	maxAge := asyncMaxAge
	if ic != nil && ic.MaxAge != nil {
		maxAge = time.Duration(*ic.MaxAge) * time.Second
	}

	passed := time.Duration(math.Ceil(p.now().Sub(ev.invokedAt).Seconds())) * time.Second
	delay := time.Duration(ev.retries+1) * p.settings().RetryBaseDelay

	return maxAge > 0 && passed+delay <= maxAge
}

// attempted is the last try of an asynchronous invocation.
type attempted struct {
	ev      *asyncEvent
	spec    *runSpec
	config  *invokeConfig
	payload []byte
}

// failed sends an invocation that will not be tried again to its on-failure
// destination and its version's dead-letter queue. A function that reserved
// no concurrency never ran, and its dead-letter message says "hi" as
// LocalStack's does; one whose runtime could not start until the event aged
// out has no answer to send, and LocalStack sends it nowhere.
func (p *Provider) failed(ctx context.Context, a *attempted, dlq, condition string) {
	if a.payload == nil && condition != conditionZeroReserved {
		return
	}

	p.toDestination(ctx, a, condition)

	if dlq == "" {
		return
	}

	err := p.toDeadLetterQueue(ctx, a, dlq)
	if err != nil {
		slog.Warn("Lambda could not send a failed invocation to its dead-letter queue", "queue", dlq, "error", err)
	}
}

// millisTimestamp is LocalStack's timestamp_millis: UTC, to the millisecond.
const millisTimestamp = "2006-01-02T15:04:05.000Z"

// invocationRecord is what a destination receives, in LocalStack's order.
type invocationRecord struct {
	Version         string          `json:"version"`
	Timestamp       string          `json:"timestamp"`
	RequestContext  recordRequest   `json:"requestContext"`
	RequestPayload  jsontext.Value  `json:"requestPayload"`
	ResponseContext *recordResponse `json:"responseContext,omitzero"`
	ResponsePayload jsontext.Value  `json:"responsePayload,omitzero"`
}

type recordRequest struct {
	RequestID              string `json:"requestId"`
	FunctionARN            string `json:"functionArn"`
	Condition              string `json:"condition"`
	ApproximateInvokeCount int    `json:"approximateInvokeCount"`
}

type recordResponse struct {
	StatusCode      int    `json:"statusCode"`
	ExecutedVersion string `json:"executedVersion"`
	FunctionError   string `json:"functionError,omitzero"`
}

// toDestination sends the invocation record to the destination its
// configuration names for condition, if it names one.
func (p *Provider) toDestination(ctx context.Context, a *attempted, condition string) {
	if a.config == nil {
		return
	}

	destination := a.config.OnFailure
	if condition == conditionSuccess {
		destination = a.config.OnSuccess
	}

	if destination == nil || *destination == "" {
		return
	}

	record := invocationRecord{
		Version: "1.0", Timestamp: p.now().UTC().Format(millisTimestamp),
		RequestContext: recordRequest{
			RequestID:              a.ev.requestID,
			FunctionARN:            qualifiedARN(a.spec.name, a.spec.qualifier, a.spec.account, a.spec.region),
			Condition:              condition,
			ApproximateInvokeCount: a.ev.retries + 1,
		},
		RequestPayload: jsontext.Value(a.ev.payload),
	}

	// A function that reserved no concurrency never ran: its record has no
	// response, and counts the tries before this one.
	if condition == conditionZeroReserved {
		record.RequestContext.ApproximateInvokeCount = a.ev.retries
	} else {
		record.ResponseContext = &recordResponse{StatusCode: http.StatusOK, ExecutedVersion: a.spec.qualifier}
		record.ResponsePayload = jsontext.Value(a.payload)

		if condition != conditionSuccess {
			record.ResponseContext.FunctionError = "Unhandled"
		}
	}

	if !record.RequestPayload.IsValid() || (record.ResponseContext != nil && !record.ResponsePayload.IsValid()) {
		slog.Warn("Lambda could not write an invocation record: a payload is not JSON", "destination", *destination)

		return
	}

	err := p.sendRecord(ctx, a.spec.account, *destination, record)
	if err != nil {
		slog.Warn("Lambda could not send an invocation result", "destination", *destination, "error", err)
	}
}

// sendRecord sends an invocation record to a destination as LocalStack's
// send_event_to_target does: to a queue as compact JSON, to a topic and to a
// function as Python's json.dumps writes it.
func (p *Provider) sendRecord(ctx context.Context, accountID, destination string, record invocationRecord) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode an invocation record: %w", err)
	}

	switch arnPart(destination, arnServicePart) {
	case destinationSQS:
		body, err := pyDumpsCompact(raw)
		if err != nil {
			return err
		}

		return p.sendToQueue(ctx, destination, string(body), nil)
	case destinationSNS:
		body, err := pyDumps(raw)
		if err != nil {
			return err
		}

		return p.publishToTopic(ctx, destination, string(body))
	case destinationLambda:
		body, err := pyDumps(raw)
		if err != nil {
			return err
		}

		return p.invokeAsync(ctx, accountID, arnPart(destination, arnRegionPart), destination, body)
	default:
		return errors.New("Lambda sends no invocation record to " + destination)
	}
}

// toDeadLetterQueue sends the event of a failed invocation to the queue or
// topic dlq names, as LocalStack's _send_to_dead_letter_queue does for a
// function: the event as json.dumps writes it, with the attributes
// RequestID, ErrorCode and ErrorMessage.
func (p *Provider) toDeadLetterQueue(ctx context.Context, a *attempted, dlq string) error {
	body, err := pyDumps(a.ev.payload)
	if err != nil {
		return err
	}

	message := "hi"

	var answer struct {
		ErrorMessage *string `json:"errorMessage"`
	}

	if json.Unmarshal(a.payload, &answer) == nil && answer.ErrorMessage != nil {
		message = *answer.ErrorMessage
	}

	attributes := map[string]any{
		"RequestID":    messageAttribute("String", randomUUID()),
		"ErrorCode":    messageAttribute("Number", "200"),
		"ErrorMessage": messageAttribute("String", message),
	}

	switch arnPart(dlq, arnServicePart) {
	case destinationSQS:
		return p.sendToQueue(ctx, dlq, string(body), attributes)
	case destinationSNS:
		return p.publishToTopic(ctx, dlq, string(body))
	default:
		return errors.New("Lambda sends no failed invocation to " + dlq)
	}
}

// messageAttribute is an SQS message attribute of a type with a value.
func messageAttribute(dataType, value string) map[string]any {
	return map[string]any{"DataType": dataType, "StringValue": value}
}
