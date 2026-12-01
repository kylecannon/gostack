package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"fmt"
	"io"

	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// sortedBody puts a JSON request body's object members in name order, so a
// seed sends the same bytes on every run and to both sides. The SDK writes a
// map's members in Go's random map order, and a server that reports the first
// bad member in request order (DynamoDB's ExpressionAttributeValues checks)
// would otherwise answer differently from run to run.
//
// It runs right after the operation's serializer, before the content length
// and the signature are computed over the body.
type sortedBody struct{}

func (sortedBody) ID() string { return "ParityDiffSortedBody" }

func (sortedBody) HandleSerialize(
	ctx context.Context, in middleware.SerializeInput, next middleware.SerializeHandler,
) (middleware.SerializeOutput, middleware.Metadata, error) {
	req, ok := in.Request.(*smithyhttp.Request)
	if ok && req.GetStream() != nil {
		body, err := io.ReadAll(req.GetStream())
		if err != nil {
			return middleware.SerializeOutput{}, middleware.Metadata{}, fmt.Errorf("read request body: %w", err)
		}

		req, err = req.SetStream(bytes.NewReader(sortMembers(body)))
		if err != nil {
			return middleware.SerializeOutput{}, middleware.Metadata{}, fmt.Errorf("set request body: %w", err)
		}

		in.Request = req
	}

	return next.HandleSerialize(ctx, in) //nolint:wrapcheck // a middleware passes the rest of the stack's error on as is
}

// sortMembers reorders body's object members by name and leaves its numbers
// and strings as written. A body that is not valid JSON is sent as is.
func sortMembers(body []byte) []byte {
	v := jsontext.Value(bytes.Clone(body))

	err := v.Format(jsontext.ReorderRawObjects(true))
	if err != nil {
		return body
	}

	return v
}

// addSortedBody inserts sortedBody after the operation's serializer.
func addSortedBody(stack *middleware.Stack) error {
	err := stack.Serialize.Insert(sortedBody{}, "OperationSerializer", middleware.After)
	if err != nil {
		return fmt.Errorf("add sorted body: %w", err)
	}

	return nil
}
