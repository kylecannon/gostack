package main

import (
	"context"
	"errors"
	"strings"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/smithy-go"
)

// The phases of a case. Every call is compared, whatever its phase; the phase
// only tells the report where in the case the call sat.
const (
	phaseSetup    = "setup"
	phaseBody     = "body"
	phaseTeardown = "teardown"
)

// Case is a named sequence of calls for one service. Setup and Teardown may be
// nil. Teardown runs even when an earlier call failed. Seed is nonzero for a
// generated case and reproduces it.
type Case struct {
	Name     string
	Seed     uint64
	Setup    func(ctx context.Context, s *Session)
	Body     func(ctx context.Context, s *Session)
	Teardown func(ctx context.Context, s *Session)
}

// Call is one SDK call of a case and its normalized answer.
type Call struct {
	Op      string `json:"op"`
	Phase   string `json:"phase"`
	Request any    `json:"request,omitzero"`
	Answer  Answer `json:"answer"`
}

// Answer is what a call returned: the output on success, or the error.
type Answer struct {
	Output any       `json:"output,omitzero"`
	Error  *APIError `json:"error,omitzero"`
}

// APIError is an error answer. Code is the modeled or unmodeled error code;
// a call that got no answer from the service has code "transport" or
// "deserialization". Fields holds the error's modeled members other than its
// message, such as CancellationReasons.
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"status,omitzero"`
	Fields  any    `json:"fields,omitzero"`
}

// side is one endpoint and its clients. Clients are safe for concurrent use,
// so every session on a side shares them.
type side struct {
	label    string
	endpoint string
	ddb      *dynamodb.Client
}

// Session records the calls of one case on one side.
type Session struct {
	side    *side
	service string
	phase   string
	calls   []Call
}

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

// call makes one SDK call through fn and records it under op.
func call[I, O, P any](
	ctx context.Context, s *Session, op string, in *I, fn func(context.Context, *I, ...func(*P)) (*O, error),
) (*O, error) {
	out, err := fn(ctx, in)
	s.record(op, in, out, err)

	return out, err
}

func (s *Session) record(op string, in, out any, err error) {
	c := Call{Op: op, Phase: s.phase, Request: normalize(s.service, toTree(in))}
	if err != nil {
		c.Answer.Error = s.errorAnswer(err)
	} else {
		c.Answer.Output = normalize(s.service, toTree(out))
	}

	s.calls = append(s.calls, c)
}

// errorAnswer reduces an SDK error to what the service said. An error that
// carries no service answer keeps its text with the endpoint's address
// replaced, so the two sides compare equal when both fail the same way.
func (s *Session) errorAnswer(err error) *APIError {
	answer := &APIError{}

	if respErr, ok := errors.AsType[*awshttp.ResponseError](err); ok {
		answer.Status = respErr.HTTPStatusCode()
	}

	if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
		answer.Code = apiErr.ErrorCode()
		answer.Message = apiErr.ErrorMessage()
		answer.Fields = normalize(s.service, errorFields(apiErr))

		return answer
	}

	answer.Code = "transport"
	if _, ok := errors.AsType[*smithy.DeserializationError](err); ok {
		answer.Code = "deserialization"
	}

	host := strings.TrimPrefix(strings.TrimPrefix(s.side.endpoint, "http://"), "https://")
	answer.Message = strings.ReplaceAll(err.Error(), host, "<endpoint>")

	return answer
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
