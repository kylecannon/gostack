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

// How an asynchronous invocation is retried: twice after the function fails,
// unless its configuration says otherwise, for as long as the event is
// younger than six hours, as LocalStack's event manager does; and after
// Lambda itself fails, without counting, waiting twice as long each time from
// 1 s up to five minutes, as AWS documents it. LocalStack waits 1 s each
// time; docs/compat.md has the divergence. A try throttled by the function's
// reservation waits 1 s each time, as in LocalStack.
const (
	asyncRetries     = 2
	asyncMaxAge      = 6 * time.Hour
	systemRetryFirst = time.Second
	systemRetryMax   = 5 * time.Minute
)

// The conditions an invocation record's requestContext names.
const (
	conditionSuccess          = "Success"
	conditionRetriesExhausted = "RetriesExhausted"
	conditionEventAgeExceeded = "EventAgeExceeded"
	conditionZeroReserved     = "ZeroReservedConcurrency"
)

// asyncEvent is an asynchronous invocation: the function as it was invoked,
// the version its first try was routed to, its payload, and how often it has
// been tried.
type asyncEvent struct {
	t target
	// fn is the function the event was queued for. A try finds the event's
	// function gone when the State holds another under its name, or none, as
	// LocalStack's stop_version drops the queue of a version deleted with its
	// function or by a reset.
	fn *function
	// version is the version every try runs, which an alias routed the first
	// to, and invokedARN the ARN the function sees it invoked by.
	version    string
	invokedARN string
	payload    []byte
	requestID  string
	invokedAt  time.Time
	retries    int
	systemRuns int
	// trace is the caller's trace header as LocalStack queues it, which
	// every try runs with.
	trace trace
	// held is the lease the event took when it was queued, which its first
	// try runs on, nil when none was free. Events of one function so take
	// their leases in the order they were queued, as LocalStack's queue of
	// the version hands them out, whatever order their goroutines start in.
	held *heldLease
}

// heldLease is a lease taken ahead of the try that runs on it.
type heldLease struct {
	spec *runSpec
	done func()
}

// leaseQueued takes the lease of ev's first try as ev is queued, nil when
// none is free or the try would not run.
func (p *Provider) leaseQueued(ev *asyncEvent) *heldLease {
	tr := p.tryOf(ev)
	if tr == nil || tr.zeroReserved {
		return nil
	}

	spec, done, err := p.lease(tr.spec)
	if err != nil {
		return nil
	}

	return &heldLease{spec: spec, done: done}
}

// enqueue runs an asynchronous invocation on a goroutine that Close waits
// for, and reports whether it could. When it could not, the lease the event
// holds is handed back.
func (p *Provider) enqueue(ev *asyncEvent) bool {
	if p.envs.goTracked(func() { p.attempt(ev) }) {
		return true
	}

	ev.held.release()
	ev.held = nil

	return false
}

// release hands the lease back. A nil lease has nothing to hand back.
func (h *heldLease) release() {
	if h != nil {
		h.done()
	}
}

// retry runs the invocation again after delay, unless Close runs first.
func (p *Provider) retry(ev *asyncEvent, delay time.Duration) {
	p.later.arm(delay, func() { p.enqueue(ev) })
}

// asyncTry is what one try of an asynchronous invocation reads before it
// runs, under one lock, as LocalStack's Poller.handle_message reads the
// version's configuration as the event comes off its queue.
type asyncTry struct {
	spec *runSpec
	// config is the configuration of the version that runs, nil when it has
	// none.
	config *invokeConfig
	// dlq is the version's dead-letter queue.
	dlq string
	// zeroReserved is set when the function reserved no concurrency.
	zeroReserved bool
}

// tryOf reads what the next try of ev runs, nil when its function was
// deleted or reset, or its version removed, since it was queued. The
// configuration is the executed version's, as LocalStack's event manager
// reads it by the version's qualifier, never the alias's.
func (p *Provider) tryOf(ev *asyncEvent) *asyncTry {
	s := p.stateAt(ev.t.account, ev.t.region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	fn := s.functions[ev.t.name]
	if fn == nil || fn != ev.fn {
		return nil
	}

	v := fn.Versions[ev.version]
	if v == nil || v.Code == nil {
		return nil
	}

	tr := &asyncTry{
		spec: specFrom(ev.t, fn, v), dlq: v.DeadLetterARN, zeroReserved: fn.Reserved != nil && *fn.Reserved == 0,
	}

	if found := fn.InvokeConfigs[ev.version]; found != nil {
		copied := *found
		tr.config = &copied
	}

	return tr
}

// attempt runs one try of an asynchronous invocation, as LocalStack's
// Poller.handle_message does: a success goes to the on-success destination;
// a failure is tried again until its retries or its age run out, then goes
// to the on-failure destination and the version's dead-letter queue. An
// invocation of a function that is gone is dropped.
func (p *Provider) attempt(ev *asyncEvent) {
	ctx := context.Background()

	held := p.startTry(ev)

	tr := p.tryOf(ev)
	if tr == nil {
		held.release()

		return
	}

	if tr.zeroReserved {
		held.release()
		p.failed(ctx, &attempted{ev: ev, spec: tr.spec, config: tr.config}, tr.dlq, conditionZeroReserved)

		return
	}

	r, err := p.runTry(ctx, ev, tr, held)
	done := &attempted{ev: ev, spec: tr.spec, config: tr.config, payload: r.payload}

	switch {
	case errors.Is(err, errShutdown):
	case err != nil:
		if !p.timeForRetry(ev, tr.config) {
			// LocalStack has no response to report for a try Lambda
			// itself failed.
			done.payload = nil
			p.failed(ctx, done, tr.dlq, conditionEventAgeExceeded)

			return
		}

		// A throttled try waits 1 s each time, as LocalStack's event manager
		// waits, which holds the event until the reservation frees.
		delay := systemRetryFirst
		if !isThrottled(err) {
			delay = systemRetryDelay(ev.systemRuns)
			ev.systemRuns++
		}

		slog.Debug("Lambda could not run an asynchronous invocation", "function", ev.invokedARN, "error", err)
		p.retry(ev, delay)
	case !r.failed:
		p.toDestination(ctx, done, conditionSuccess)
	case ev.retries >= maxRetries(tr.config):
		p.failed(ctx, done, tr.dlq, conditionRetriesExhausted)
	case !p.timeForRetry(ev, tr.config):
		p.failed(ctx, done, tr.dlq, conditionEventAgeExceeded)
	default:
		ev.retries++
		ev.systemRuns = 0

		p.retry(ev, time.Duration(ev.retries)*p.settings().RetryBaseDelay)
	}
}

// startTry takes the lease ev holds, nil when it holds none; beforeTry, when
// set, holds the try here.
func (p *Provider) startTry(ev *asyncEvent) *heldLease {
	held := ev.held
	ev.held = nil

	if p.beforeTry != nil {
		p.beforeTry()
	}

	return held
}

// runTry runs one try of ev on held, or on a lease of its own when held is
// nil. held is handed back whether or not the try runs.
func (p *Provider) runTry(ctx context.Context, ev *asyncEvent, tr *asyncTry, held *heldLease) (result, error) {
	eng, h, err := p.engineAndHost(ctx)
	if err != nil {
		held.release()

		return result{}, err
	}

	return p.run(ctx, &invocationRun{
		spec: tr.spec, eng: eng, host: h, payload: ev.payload, invokedARN: ev.invokedARN,
		requestID: ev.requestID, trace: ev.trace, held: held,
	})
}

// systemRetryDelay is how long the try after the nth in a row that Lambda
// itself failed waits: 1 s, doubling each time, up to five minutes.
func systemRetryDelay(n int) time.Duration {
	delay := systemRetryFirst

	for range n {
		delay *= 2
		if delay >= systemRetryMax {
			return systemRetryMax
		}
	}

	return delay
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

// failed sends an invocation that will not be tried again where LocalStack's
// event manager sends it. A function that reserved no concurrency never ran:
// its record goes to the on-failure destination, and nothing to its
// dead-letter queue, where LocalStack's json.loads of the missing response
// raises before a message is written. A try with no response, whose runtime
// could not start until the event aged out, goes nowhere: the same json.loads
// raises before the record is written. Any other goes to the on-failure
// destination and the version's dead-letter queue.
func (p *Provider) failed(ctx context.Context, a *attempted, dlq, condition string) {
	if condition == conditionZeroReserved {
		p.toDestination(ctx, a, condition)

		return
	}

	if a.payload == nil {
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

		return p.publishToTopic(ctx, destination, string(body), nil)
	case destinationLambda:
		body, err := pyDumps(raw)
		if err != nil {
			return err
		}

		return p.invokeEventOf(ctx, accountID, arnPart(destination, arnRegionPart), destination, body)
	default:
		return errors.New("Lambda sends no invocation record to " + destination)
	}
}

// errNoErrorMessage is a response LocalStack sends no dead-letter message
// for: JSON that is not an object, whose errorMessage raises a TypeError in
// _prepare_messages_to_dlq, or whose errorMessage is not a string.
var errNoErrorMessage = errors.New("the response has no errorMessage a dead-letter message can carry")

// toDeadLetterQueue sends the event of a failed invocation to the queue or
// topic dlq names, as LocalStack's _send_to_dead_letter_queue does for a
// function: the event as json.dumps writes it, with the attributes
// RequestID, ErrorCode and ErrorMessage, the response's errorMessage or
// "hi" when it has none.
func (p *Provider) toDeadLetterQueue(ctx context.Context, a *attempted, dlq string) error {
	body, err := pyDumps(a.ev.payload)
	if err != nil {
		return err
	}

	message, err := deadLetterMessage(a.payload)
	if err != nil {
		return err
	}

	attributes := []attribute{
		{name: "RequestID", dataType: "String", value: randomUUID()},
		{name: "ErrorCode", dataType: "Number", value: "200"},
		{name: "ErrorMessage", dataType: "String", value: message},
	}

	switch arnPart(dlq, arnServicePart) {
	case destinationSQS:
		return p.sendToQueue(ctx, dlq, string(body), attributes)
	case destinationSNS:
		return p.publishToTopic(ctx, dlq, string(body), attributes)
	default:
		return errors.New("Lambda sends no failed invocation to " + dlq)
	}
}

// deadLetterMessage is the ErrorMessage of a dead-letter message, as
// _prepare_messages_to_dlq reads json.loads(result)["errorMessage"]: "hi"
// when the response is not JSON or has no errorMessage, errNoErrorMessage
// when LocalStack sends nothing.
func deadLetterMessage(response []byte) (string, error) {
	if !jsontext.Value(response).IsValid() {
		return "hi", nil
	}

	var answer any

	err := json.Unmarshal(response, &answer)
	if err != nil {
		return "", fmt.Errorf("read the response: %w", err)
	}

	fields, ok := answer.(map[string]any)
	if !ok {
		return "", errNoErrorMessage
	}

	message, found := fields["errorMessage"]
	if !found {
		return "hi", nil
	}

	// boto3 refuses a StringValue that is not a string, and nothing is sent.
	text, isString := message.(string)
	if !isString {
		return "", errNoErrorMessage
	}

	return text, nil
}
