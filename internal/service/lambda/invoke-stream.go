package lambda

import (
	"context"
	"errors"
	"net/http"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/kylecannon/gostack/internal/protocol/eventstream"
	"github.com/kylecannon/gostack/internal/request"
)

// InvokeWithResponseStream runs a function as Invoke does and answers its
// result as an event stream: the payload as one PayloadChunk, then an
// InvokeComplete with the log tail LogType Tail asks for. A function error
// sends no chunk; its InvokeComplete carries ErrorCode Unhandled and the
// error payload as ErrorDetails. lambda-runtime-init hands gostack a result
// whole, so a function that streams its response is answered in one chunk
// once it ends, as a function URL in RESPONSE_STREAM mode is. DryRun answers
// 204 with no stream. LocalStack Community answers this operation 501.
func (p *Provider) InvokeWithResponseStream(
	ctx context.Context, in *lambdaapi.InvokeWithResponseStreamInput,
) (*lambdaapi.InvokeWithResponseStreamOutput, error) {
	switch typ := str(in.InvocationType); typ {
	case "", invokeSync, invokeDryRun:
	default:
		return nil, validation("1 validation error detected: Value '" + typ + "' at 'invocationType' failed to " +
			"satisfy constraint: Member must satisfy enum value set: [RequestResponse, DryRun]")
	}

	out, err := p.Invoke(ctx, &lambdaapi.InvokeInput{
		FunctionName: in.FunctionName, InvocationType: in.InvocationType, LogType: in.LogType,
		ClientContext: in.ClientContext, Qualifier: in.Qualifier, Payload: in.Payload, TenantId: in.TenantId,
	})
	if err != nil {
		return nil, err
	}

	if str(in.InvocationType) == invokeDryRun {
		return &lambdaapi.InvokeWithResponseStreamOutput{StatusCode: new(int32(http.StatusNoContent))}, nil
	}

	events := &lambdaapi.InvokeWithResponseStreamResponseEvent{
		InvokeComplete: &lambdaapi.InvokeWithResponseStreamCompleteEvent{LogResult: out.LogResult},
	}

	if out.FunctionError != nil {
		events.InvokeComplete.ErrorCode = out.FunctionError
		events.InvokeComplete.ErrorDetails = new(string(out.Payload))
	} else {
		events.PayloadChunk = &lambdaapi.InvokeResponseStreamUpdate{Payload: out.Payload}
	}

	return &lambdaapi.InvokeWithResponseStreamOutput{
		StatusCode: new(int32(http.StatusOK)), ExecutedVersion: out.ExecutedVersion, EventStream: events,
		ResponseStreamContentType: new(eventstream.ContentType),
	}, nil
}

// InvokeAsync is the deprecated asynchronous invoke: the request body is the
// event, run as Invoke runs an Event invocation, and the answer is 202. AWS
// still serves it for the AWS CLI's invoke-async; LocalStack Community answers
// it 501. The caller's X-Amzn-Trace-Id is not passed on, as the model says.
func (p *Provider) InvokeAsync(
	ctx context.Context, in *lambdaapi.InvokeAsyncInput,
) (*lambdaapi.InvokeAsyncOutput, error) {
	payload, err := invokeArgs(ctx)
	if err != nil {
		return nil, err
	}

	_, err = p.Invoke(context.WithValue(ctx, untracedKey{}, true), &lambdaapi.InvokeInput{
		FunctionName: in.FunctionName, InvocationType: new(invokeEvent), Payload: payload,
	})
	if err != nil {
		return nil, err
	}

	return &lambdaapi.InvokeAsyncOutput{Status: new(int32(http.StatusAccepted))}, nil
}

// invokeArgs reads the body of the call in ctx, InvokeAsync's event, as the
// generated reader reads Invoke's: charged to the bodies in flight, held to
// the request's cap, and answered as Invoke answers one that does not read.
// An empty body is no payload, as it is to Invoke.
func invokeArgs(ctx context.Context) ([]byte, error) {
	rc, ok := request.From(ctx)
	if !ok || rc.Request == nil || rc.Request.Body == nil {
		return nil, nil
	}

	body, err := protocol.ReadRequest(rc.Request)

	switch {
	case errors.Is(err, protocol.ErrBusy):
		return nil, protocol.ThrottledJSON()
	case protocol.OverRequest(rc.Request, len(body)):
		return nil, protocol.BodyTooLarge()
	case err != nil:
		return nil, malformedBody()
	case len(body) == 0:
		return nil, nil
	}

	return body, nil
}

// malformedBody is the generated decoder's answer to a body that does not
// read.
func malformedBody() *awserr.Error {
	return &awserr.Error{
		Code: "SerializationException", Message: "The request body is not well-formed or does not match the model.",
		StatusCode: http.StatusBadRequest, Fault: awserr.FaultSender,
	}
}
