package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/url"
	"strings"

	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// sortedBody puts a request body in a fixed order (sortBody), so a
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

		sorted, err := sortBody(req.Header.Get("Content-Type"), body)
		if err != nil {
			return middleware.SerializeOutput{}, middleware.Metadata{}, err
		}

		req, err = req.SetStream(bytes.NewReader(sorted))
		if err != nil {
			return middleware.SerializeOutput{}, middleware.Metadata{}, fmt.Errorf("set request body: %w", err)
		}

		in.Request = req
	}

	return next.HandleSerialize(ctx, in) //nolint:wrapcheck // a middleware passes the rest of the stack's error on as is
}

var errRequestBody = errors.New("request body")

// sortBody puts body in a fixed order by its media type. A JSON body gets its
// object members in name order, numbers and strings as written; a form body
// (the query protocol) gets its keys in name order, each key's values in the
// order sent. Any other body is sent as is. A JSON or form body that does not
// parse is an error: sent unsorted it would break the seed's reproduction
// without a sign.
func sortBody(contentType string, body []byte) ([]byte, error) {
	if len(body) == 0 {
		return body, nil
	}

	media, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return body, nil //nolint:nilerr // a body of no parsable type is not one this sorts
	}

	switch {
	case media == "application/json" || strings.HasPrefix(media, "application/x-amz-json-"):
		v := jsontext.Value(bytes.Clone(body))

		err := v.Format(jsontext.ReorderRawObjects(true))
		if err != nil {
			return nil, fmt.Errorf("%w: %s does not parse: %w", errRequestBody, media, err)
		}

		return v, nil
	case media == "application/x-www-form-urlencoded":
		form, err := url.ParseQuery(string(body))
		if err != nil {
			return nil, fmt.Errorf("%w: %s does not parse: %w", errRequestBody, media, err)
		}

		return []byte(form.Encode()), nil
	default:
		return body, nil
	}
}

// addSortedBody inserts sortedBody after the operation's serializer.
func addSortedBody(stack *middleware.Stack) error {
	err := stack.Serialize.Insert(sortedBody{}, "OperationSerializer", middleware.After)
	if err != nil {
		return fmt.Errorf("add sorted body: %w", err)
	}

	return nil
}
