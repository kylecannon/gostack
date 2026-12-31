package stepfunctions

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/sdk"
)

// Task states call other services through internal/inproc, and answer
// SendTaskSuccess, SendTaskFailure and SendTaskHeartbeat through the task
// tokens their executions register. Both the tokens and the activities live in
// a State behind its taskMu, which an execution takes under its own lock: no
// code holding taskMu calls into an execution.

// serviceCall is the call of one service integration: the parameters the
// operation requires, and the call.
type serviceCall struct {
	required []string
	call     func(ctx context.Context, h host, region string, params *asl.Object) (any, error)
}

// serviceCalls are the calls of the service integrations, by service and
// action as asl names them. Another integration is one entry here and one in
// asl's serviceTasks.
var serviceCalls = map[string]serviceCall{
	"lambda:invoke":   {required: []string{"FunctionName"}, call: lambdaInvoke},
	"sqs:sendmessage": {required: []string{"QueueUrl", "MessageBody"}, call: sqsSendMessage},
}

// Call makes a Task state's service call in the execution's account, or in
// the account of the role its Credentials name. An integration without an
// entry in serviceCalls is called from its service's model.
func (h host) Call(ctx context.Context, c *asl.ServiceCall) (any, error) {
	in := h
	in.account = roleAccount(c.Role, h.account)

	sc, ok := serviceCalls[c.Service+":"+strings.ToLower(c.Action)]
	if !ok {
		return in.sdkCall(ctx, c)
	}

	params, _ := c.Parameters.(*asl.Object)
	if params == nil {
		params = asl.NewObject()
	}

	err := missingParameters(params, sc.required)
	if err != nil {
		return nil, err
	}

	return sc.call(ctx, in, c.Region, params)
}

// roleAccount is the account of the role ARN role, or account when role is
// not an ARN with one.
func roleAccount(role, account string) string {
	parts := strings.Split(role, ":")
	if len(parts) < 6 || parts[0] != "arn" || parts[4] == "" {
		return account
	}

	return parts[4]
}

// sdkService is the model of the service a call's integration calls: the
// <api> of aws-sdk:<api>, or the integration's own service.
func sdkService(service string) (*sdk.Service, string) {
	api := strings.TrimPrefix(service, "aws-sdk:")
	name := sdk.BotoName(api)

	return sdk.Lookup(name), name
}

// sdkCall makes c as boto3 makes it for LocalStack: the parameters
// normalised to the operation's input, the request its protocol sends, and
// the answer as botocore parses it.
func (h host) sdkCall(ctx context.Context, c *asl.ServiceCall) (any, error) {
	svc, name := sdkService(c.Service)
	if svc == nil {
		return nil, errors.New("Unknown service: '" + name + "'")
	}

	op := svc.Operation(c.Action)
	if op == nil {
		return nil, errors.New(
			"No api action named '" + c.Action + "' available for service '" + name + "'.")
	}

	call, err := svc.Request(op, svc.Normalize(op, c.Parameters), h.account, c.Region)
	if err != nil {
		return nil, err //nolint:wrapcheck // the error is the task's cause as it is.
	}

	resp, err := h.p.logs.Do(ctx, call)
	if err != nil {
		return nil, err //nolint:wrapcheck // the error is the task's cause as it is.
	}

	if !resp.OK() {
		// botocore keeps a json code, and a query-compatible service's query
		// code only beside it, so the code finds the exception.
		se := serviceError(resp)
		se.Exception = svc.Exception(se.Code)
		se.Service = strings.ReplaceAll(svc.Metadata.ServiceID, " ", "")

		return nil, se
	}

	return svc.Response(op, resp) //nolint:wrapcheck // the error is the task's cause as it is.
}

// Normalize cases the members of the answer of c's action as Step Functions
// does.
func (host) Normalize(c *asl.ServiceCall, out any) any {
	svc, _ := sdkService(c.Service)
	if svc == nil {
		return out
	}

	op := svc.Operation(c.Action)
	if op == nil {
		return out
	}

	return svc.Cased(op, out)
}

// missingParameters is the error boto3 raises before it sends a call that
// lacks a required parameter, which LocalStack fails the task with as
// States.Runtime; nil when params has them all.
func missingParameters(params *asl.Object, required []string) error {
	var b strings.Builder

	for _, name := range required {
		if _, ok := params.Get(name); !ok {
			b.WriteString("\nMissing required parameter in input: \"" + name + "\"")
		}
	}

	if b.Len() == 0 {
		return nil
	}

	return errors.New("Parameter validation failed:" + b.String())
}

// Lambda's invoke path and the headers of its answer.
const (
	lambdaService       = "lambda"
	lambdaFunctionsPath = "/2015-03-31/functions/"
)

// lambdaInvoke is Lambda's Invoke, answered as boto3 hands it to LocalStack:
// the status, the function error, the log tail and the version, then the
// payload, read as JSON when it is.
func lambdaInvoke(ctx context.Context, h host, region string, params *asl.Object) (any, error) {
	header := http.Header{}

	for name, field := range map[string]string{
		"X-Amz-Invocation-Type": "InvocationType", "X-Amz-Log-Type": "LogType", "X-Amz-Client-Context": "ClientContext",
	} {
		if v, ok := params.Get(field); ok && v != nil {
			header.Set(name, paramText(params, field))
		}
	}

	var query url.Values
	if v, ok := params.Get("Qualifier"); ok && v != nil {
		query = url.Values{"Qualifier": {paramText(params, "Qualifier")}}
	}

	resp, err := h.p.logs.Do(ctx, inproc.Call{
		Account: h.account, Region: region, Service: lambdaService, Method: http.MethodPost,
		Path:  lambdaFunctionsPath + paramText(params, "FunctionName") + "/invocations",
		Query: query, Header: header, Body: []byte(paramText(params, "Payload")),
	})
	if err != nil {
		return nil, err //nolint:wrapcheck // the error is the task's cause as it is.
	}

	if !resp.OK() {
		return nil, serviceError(resp)
	}

	out := asl.NewObject()
	out.Set("StatusCode", int64(resp.Status))

	for _, m := range []struct{ field, header string }{
		{"FunctionError", "X-Amz-Function-Error"},
		{"LogResult", "X-Amz-Log-Result"},
		{"ExecutedVersion", "X-Amz-Executed-Version"},
	} {
		if v := resp.Header.Get(m.header); v != "" {
			out.Set(m.field, v)
		}
	}

	payload, err := asl.ParseJSON(string(resp.Body))
	if err != nil {
		payload = string(resp.Body)
	}

	out.Set("Payload", payload)

	return out, nil
}

// sqsSendMessage is SQS's SendMessage, answered with the members of its
// output in the order of their shape.
func sqsSendMessage(ctx context.Context, h host, region string, params *asl.Object) (any, error) {
	resp, err := h.p.logs.Do(ctx, inproc.Call{
		Account: h.account, Region: region, Service: "sqs", Target: "AmazonSQS.SendMessage",
		Body: []byte(asl.Compact(params)),
	})
	if err != nil {
		return nil, err //nolint:wrapcheck // the error is the task's cause as it is.
	}

	if !resp.OK() {
		return nil, serviceError(resp)
	}

	v, err := asl.ParseJSON(string(resp.Body))
	if err != nil {
		return nil, err //nolint:wrapcheck // the error is the task's cause as it is.
	}

	got, _ := v.(*asl.Object)
	out := asl.NewObject()

	for _, k := range []string{
		"MD5OfMessageBody", "MD5OfMessageAttributes", "MD5OfMessageSystemAttributes", "MessageId", "SequenceNumber",
	} {
		if got == nil {
			break
		}

		if v, ok := got.Get(k); ok {
			out.Set(k, v)
		}
	}

	return out, nil
}

// serviceError is the botocore ClientError of a failed call: the code its
// answer names and its message.
func serviceError(resp inproc.Response) *asl.ServiceError {
	failure := resp.Failure()

	return &asl.ServiceError{
		Code: failure.Code, Message: failure.Message, Status: resp.Status,
		RequestID: cmp.Or(resp.Header.Get("X-Amzn-Requestid"), resp.Header.Get("X-Amz-Request-Id")),
		HostID:    resp.Header.Get("X-Amz-Id-2"),
	}
}

// Register makes c's token answer SendTask* calls in the execution's account
// and region until the execution is forgotten, which a STANDARD one is not.
func (h host) Register(c *asl.Callback) func() {
	s := h.p.states.Get(h.account, h.region)

	s.taskMu.Lock()
	s.tokens[c.Token] = c
	if !h.kept {
		s.execTokens[h.execution] = append(s.execTokens[h.execution], c.Token)
	}
	s.taskMu.Unlock()

	return func() {
		s.taskMu.Lock()
		delete(s.tokens, c.Token)
		s.taskMu.Unlock()
	}
}

// forgetTokens unregisters the tokens of the execution arn.
func (s *State) forgetTokens(arn string) {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()

	for _, t := range s.execTokens[arn] {
		delete(s.tokens, t)
	}

	delete(s.execTokens, arn)
}

// callback is the task that token answers for in the call's place, nil for
// none.
func (c call) callback(token string) *asl.Callback {
	c.state.taskMu.Lock()
	defer c.state.taskMu.Unlock()

	return c.state.tokens[token]
}

// SendTaskSuccess ends the task that waits for the token with output.
func (p *Provider) SendTaskSuccess(
	ctx context.Context, in *sfnapi.SendTaskSuccessInput,
) (*sfnapi.SendTaskSuccessOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	if cb := c.callback(deref(in.TaskToken)); cb != nil && cb.Succeed(deref(in.Output)) {
		return &sfnapi.SendTaskSuccessOutput{}, nil
	}

	return nil, sfnapi.NewInvalidToken("Invalid token")
}

// SendTaskFailure fails the task that waits for the token.
func (p *Provider) SendTaskFailure(
	ctx context.Context, in *sfnapi.SendTaskFailureInput,
) (*sfnapi.SendTaskFailureOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	if cb := c.callback(deref(in.TaskToken)); cb != nil && cb.Fail(in.Error, in.Cause) {
		return &sfnapi.SendTaskFailureOutput{}, nil
	}

	return nil, sfnapi.NewInvalidToken("Invalid token")
}

// SendTaskHeartbeat restarts the heartbeat of the task that waits for the
// token.
func (p *Provider) SendTaskHeartbeat(
	ctx context.Context, in *sfnapi.SendTaskHeartbeatInput,
) (*sfnapi.SendTaskHeartbeatOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	if cb := c.callback(deref(in.TaskToken)); cb != nil && cb.Heartbeat() {
		return &sfnapi.SendTaskHeartbeatOutput{}, nil
	}

	return nil, sfnapi.NewInvalidToken("")
}
