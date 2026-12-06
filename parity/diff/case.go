package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"

	"github.com/aws/smithy-go"
)

// The phases of a case. Every call is compared, whatever its phase; the phase
// tells the report where in the case the call sat, and a setup call that
// fails on both sides stops the run (setupFailure).
const (
	phaseSetup    = "setup"
	phaseBody     = "body"
	phaseTeardown = "teardown"
)

// errNoAnswer marks a call that got no answer from the service: a transport
// error, a timeout or a body the SDK could not read. Two dead servers would
// otherwise compare equal, so it stops the run.
var errNoAnswer = errors.New("a call got no answer from the service")

// Case is a named sequence of calls for one service. Setup and Teardown may be
// nil. Teardown runs even when an earlier call failed. Seed is nonzero for a
// generated case and reproduces it. SetupMayFail lets a setup call fail on
// both sides, for a case whose setup is under test. Cross, when set, runs on
// each side after both bodies, with the other side's session as peer, before
// teardown (cross.go).
type Case struct {
	Name         string
	Seed         uint64
	SetupMayFail bool
	Setup        func(ctx context.Context, s *Session)
	Body         func(ctx context.Context, s *Session)
	Cross        func(ctx context.Context, s, peer *Session)
	Teardown     func(ctx context.Context, s *Session)
}

// Call is one SDK call of a case and its normalized answer. Service is the
// service the call went to, whose rules normalized it: an SNS case reads
// what SNS delivered with SQS calls.
type Call struct {
	Service string `json:"service"`
	Op      string `json:"op"`
	Phase   string `json:"phase"`
	Request any    `json:"request,omitzero"`
	Answer  Answer `json:"answer"`
}

// Answer is what a call returned: the decoded output on success, or the
// error, and the HTTP response it was decoded from.
type Answer struct {
	Output any         `json:"output,omitzero"`
	Error  *APIError   `json:"error,omitzero"`
	Wire   *wireAnswer `json:"wire,omitzero"`
}

// APIError is an error answer: the modeled or unmodeled error code and
// message. Fields holds the error's modeled members other than its message,
// such as CancellationReasons.
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Fields  any    `json:"fields,omitzero"`
}

// wireAnswer is the HTTP response as it was sent: the status, the service's
// compared headers and the body, decoded from JSON or XML (or the text of a
// body that is neither), so a member the SDK does not model, or one it decodes
// to the same value either way, is still compared.
type wireAnswer struct {
	Status  int            `json:"status"`
	Headers map[string]any `json:"headers,omitzero"`
	Body    any            `json:"body,omitzero"`
}

// side is one endpoint and its clients, one per registered service by name;
// each service's file reads its own through a typed accessor. Clients are
// safe for concurrent use, so every session on a side shares them.
type side struct {
	label    string
	endpoint string
	clients  map[string]any
}

// Session records the calls of one case on one side.
type Session struct {
	side    *side
	service string
	phase   string
	calls   []Call
	// labels names what the session's calls created (labels), whichever
	// service each call went to.
	labels labels
	// unmet holds, for each setup that answered nothing the case needs, the
	// number of calls made before it ended (setupFailure).
	unmet []int
	// fatal is the first call that got no answer.
	fatal error
	// applied holds each service whose rules normalized something the
	// session recorded, which the report lists the rules of.
	applied map[string]bool
	// kept holds what the body kept for the peer's Cross (cross.go).
	kept map[string][]byte
}

// label records each resource a successful call to svc created, when the
// service's rules name one, under the index the call is about to take. An id
// already labelled keeps its label: a FIFO publish the topic deduplicated
// answers the first publish's MessageId, and that id stays the first call's.
func (s *Session) label(svc, op string, out any) {
	sr := rulesOf(svc)
	if sr == nil || sr.created == nil {
		return
	}

	for _, c := range sr.created(op, out) {
		if c.id == "" {
			continue
		}

		if s.labels == nil {
			s.labels = labels{}
		}

		if _, ok := s.labels[c.id]; !ok {
			s.labels[c.id] = labelOf(c.noun, len(s.calls)+1)
		}
	}
}

// fact records a check a case made on one side's raw answers, such as a data
// key that decrypts to the plaintext the same side returned, as a call of op
// "fact" whose answer is value. Both sides record it at the same point, so
// it is compared like any call; it sends nothing.
func (s *Session) fact(name string, value any) {
	s.calls = append(s.calls, Call{
		Service: s.service, Op: opFact, Phase: s.phase, Request: map[string]any{"fact": name},
		Answer: Answer{Output: value},
	})
}

// opFact is the operation a fact is recorded under.
const opFact = "fact"

func newSession(sd *side, service string) *Session {
	return &Session{side: sd, service: service, phase: phaseSetup}
}

// run executes the case: setup, body, then teardown.
func (s *Session) run(ctx context.Context, c *Case) []Call {
	if c.Setup != nil {
		s.phase = phaseSetup
		c.Setup(ctx, s)
	}

	if c.Body != nil {
		s.phase = phaseBody
		c.Body(ctx, s)
	}

	if c.Teardown != nil {
		s.phase = phaseTeardown
		c.Teardown(context.WithoutCancel(ctx), s)
	}

	return s.calls
}

// setup runs fn's calls as setup calls and answers what fn answers: what
// the later calls need from them, such as the ARN a create answered, or ""
// when they answered none. A case's body calls it around a create whose
// answer the later calls use, such as a platform endpoint whose ARN the server
// chooses: when that create fails on both sides, or succeeds on both without
// what the case needs (a Subscribe answering "pending confirmation"), the run
// stops (setupFailure) instead of comparing what follows from nothing.
func (s *Session) setup(fn func() string) string {
	prev := s.phase
	s.phase = phaseSetup
	got := fn()
	s.phase = prev

	if got == "" {
		s.unmet = append(s.unmet, len(s.calls))
	}

	return got
}

// captureKey carries a call's *capture to the HTTP transport.
type captureKey struct{}

// capture is the HTTP response of one call, filled by capturing.
type capture struct {
	status int
	header http.Header
	body   []byte
}

// capturing keeps a copy of each response a call made under a captureKey.
// Retries are off, so a call makes one request. It sends each request body
// as a readOnlyBody.
type capturing struct {
	next http.RoundTripper
}

// readOnlyBody is a request body with only Read and Close. The SDK closes a
// request body once the response headers arrive, and its body's WriteTo
// answers io.EOF as an error after that Close. net/http's transport, which
// sends the body and then copies what follows it to io.Discard to check
// nothing does, can reach that check after the response arrived; with WriteTo
// it fails the write and closes the connection the response body is still
// read from. Hiding WriteTo sends the check through Read, and the SDK's
// body Read answers io.EOF after its Close, which the check takes for the
// body's end. A body whose Read fails after Close would still break it.
type readOnlyBody struct{ io.ReadCloser }

func (c capturing) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil && req.Body != http.NoBody {
		req = req.Clone(req.Context())
		req.Body = readOnlyBody{req.Body}
	}

	resp, err := c.next.RoundTrip(req)
	if err != nil {
		return nil, err //nolint:wrapcheck // a RoundTripper returns its transport's error as is
	}

	got, ok := req.Context().Value(captureKey{}).(*capture)
	if !ok {
		return resp, nil
	}

	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	got.status, got.header, got.body = resp.StatusCode, resp.Header.Clone(), body
	resp.Body = io.NopCloser(bytes.NewReader(body))

	return resp, nil
}

// call makes one SDK call through fn and records it under op, normalized by
// the rules of the service fn's client belongs to (serviceOf).
func call[I, O, P any](
	ctx context.Context, s *Session, op string, in *I, fn func(context.Context, *I, ...func(*P)) (*O, error),
) (*O, error) {
	got := &capture{}
	out, err := fn(context.WithValue(ctx, captureKey{}, got), in)
	s.record(serviceOf[P](), op, in, out, err, got)

	return out, err
}

func (s *Session) record(svc, op string, in, out any, err error, got *capture) {
	if err == nil {
		s.label(svc, op, out)
	}

	c := Call{Service: svc, Op: op, Phase: s.phase, Request: s.normalize(svc, op, toTree(in))}

	apiErr, isAPIErr := errors.AsType[smithy.APIError](err)

	switch {
	case err != nil && !isAPIErr, got.status == 0:
		if s.fatal == nil {
			s.fatal = fmt.Errorf("%w: side %s, %s: %w", errNoAnswer, s.side.label, op, err)
		}

		return
	case err != nil:
		c.Answer.Error = &APIError{
			Code:    apiErr.ErrorCode(),
			Message: normalizeMessage(svc, s.labels, apiErr.ErrorMessage()),
			Fields:  s.normalize(svc, op, errorFields(apiErr)),
		}
	default:
		c.Answer.Output = s.normalize(svc, op, toTree(out))
	}

	// The wire body is shaped after the answer as decoded, before any rule
	// ran: a rule that sorts a list would leave its elements beside other
	// elements of the body.
	c.Answer.Wire = s.wire(svc, op, got, toTree(out))
	s.calls = append(s.calls, c)
}

// wire builds the compared form of a response to a call to svc: its status,
// the headers the service's rules name and the body, decoded when it is JSON
// or XML. decoded is the answer as the SDK decoded it, not normalized, which
// gives an empty XML list its type (emptyLists).
func (s *Session) wire(svc, op string, got *capture, decoded any) *wireAnswer {
	w := &wireAnswer{Status: got.status}
	sr := rulesOf(svc)

	if sr != nil {
		for _, h := range sr.headers {
			v := got.header.Get(h.name)

			switch {
			case len(got.header.Values(h.name)) == 0:
			case h.normalize:
				w.Headers = setKey(w.Headers, h.name, normalized)
			default:
				w.Headers = setKey(w.Headers, h.name, v)
			}
		}
	}

	if len(got.body) == 0 {
		return w
	}

	body, ok := decodeBody(got.body)
	if !ok {
		w.Body = string(got.body)

		return w
	}

	if m, ok := body.(map[string]any); ok {
		normalizeMessages(svc, s.labels, m)
		emptyLists(sr, op, m, decoded)
	}

	w.Body = s.normalize(svc, op, body)

	return w
}

// normalizeMessages normalizes the message members of an error body: at the
// top of a JSON body, and under ErrorResponse.Error in a query protocol XML
// body.
func normalizeMessages(service string, l labels, m map[string]any) {
	holders := []map[string]any{m}

	if e, ok := lookup(m, xmlErrorPath); ok {
		if em, ok := e.(map[string]any); ok {
			holders = append(holders, em)
		}
	}

	for _, h := range holders {
		for _, k := range []string{"message", "Message"} {
			if msg, ok := h[k].(string); ok {
				h[k] = normalizeMessage(service, l, msg)
			}
		}
	}
}

// xmlErrorPath is where a query protocol error body holds its Code and
// Message.
const xmlErrorPath = "ErrorResponse.Error"

// decodeBody decodes a JSON body, or an XML one (the query protocol). ok is
// false for a body that is neither, which is compared as text.
func decodeBody(raw []byte) (any, bool) {
	var body any

	err := json.Unmarshal(raw, &body)
	if err == nil {
		return body, true
	}

	if !bytes.HasPrefix(bytes.TrimSpace(raw), []byte("<")) {
		return nil, false
	}

	body, err = xmlTree(raw)

	return body, err == nil
}

func setKey(m map[string]any, k string, v any) map[string]any {
	if m == nil {
		m = map[string]any{}
	}

	m[k] = v

	return m
}

// errorFields returns the modeled members of an error other than its message
// and code override, or nil when it has none.
func errorFields(err smithy.APIError) any {
	fields, ok := toTree(err).(map[string]any)
	if !ok {
		return nil
	}

	delete(fields, "Message")
	delete(fields, "ErrorCodeOverride")
	// smithy.GenericAPIError's own members, already in Code and Message.
	delete(fields, "Code")
	delete(fields, "Fault")

	if len(fields) == 0 {
		return nil
	}

	return fields
}

// setupFailure reports a setup call that failed on both sides, or a setup
// that answered nothing the case needs on both sides at the same point (the
// sessions' unmet): the case would then compare two equal failures and pass
// without testing anything.
func setupFailure(c *Case, a, b *Session) error {
	if c.SetupMayFail {
		return nil
	}

	for _, n := range a.unmet {
		if slices.Contains(b.unmet, n) {
			return &unmetError{calls: n}
		}
	}

	return failedOnBoth(a.calls, b.calls)
}

// unmetError is a setup that answered nothing the case needs on both sides
// (Session.setup): calls is the number of calls the case made before it
// ended, so a test can tell which setup it was.
type unmetError struct {
	calls int
}

func (e *unmetError) Error() string {
	return fmt.Sprintf("the setup ending at call %d answered nothing the case needs on either side", e.calls)
}

// failedOnBoth reports the first setup call that failed on both sides.
func failedOnBoth(a, b []Call) error {
	for i, ca := range a {
		if i >= len(b) {
			break
		}

		cb := b[i]
		if ca.Phase == phaseSetup && cb.Phase == phaseSetup && ca.Answer.Error != nil && cb.Answer.Error != nil {
			return fmt.Errorf("setup call %d (%s) failed on both sides: a %s, b %s",
				i+1, ca.Op, compact(ca.Answer.Error), compact(cb.Answer.Error))
		}
	}

	return nil
}
