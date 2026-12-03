// Package logsink appends a service's output to CloudWatch Logs, as Lambda
// writes a function's output. It calls PutLogEvents through internal/inproc,
// the path an outside client's call takes, and creates the log group and log
// stream when the first write finds them missing, as LocalStack's Lambda does
// (lambda_/invocation/logs.py).
//
// It imports no package of the logs service: the calls are hand-built json
// 1.1, so a service that writes logs depends on the gateway alone.
package logsink

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kylecannon/gostack/internal/inproc"
)

const (
	// service is CloudWatch Logs' signing name.
	service = "logs"
	// targetPrefix is the X-Amz-Target prefix of its operations.
	targetPrefix = "Logs_20140328."
	// contentType is its protocol, json 1.1.
	contentType = "application/x-amz-json-1.1"

	notFound      = "ResourceNotFoundException"
	alreadyExists = "ResourceAlreadyExistsException"

	// keyGroup and keyStream are the members that name the group and stream.
	keyGroup  = "logGroupName"
	keyStream = "logStreamName"
)

// ErrRejected is wrapped by the error of a call CloudWatch Logs answered with
// a failure.
var ErrRejected = errors.New("cloudwatch logs rejected the call")

// Event is one line of output.
type Event struct {
	Timestamp time.Time
	Message   string
}

// Sink writes events to the CloudWatch Logs of this process.
type Sink struct {
	client *inproc.Client
}

// New returns a Sink that is not bound: Put fails with inproc.ErrNotBound
// until Bind gives it the gateway's handler.
func New() *Sink {
	return &Sink{client: inproc.New()}
}

// Bind gives the Sink the handler it calls, normally the gateway's. It fits a
// service.Registration's Bind.
func (s *Sink) Bind(h http.Handler) {
	s.client.Bind(h)
}

// Put appends events to a log stream of the account and region, creating the
// group and the stream if the first try finds either missing. The events are
// sent in timestamp order, as PutLogEvents requires.
func (s *Sink) Put(ctx context.Context, account, region, group, stream string, events []Event) error {
	if len(events) == 0 {
		return nil
	}

	sorted := slices.Clone(events)
	slices.SortStableFunc(sorted, func(a, b Event) int {
		return cmp.Compare(a.Timestamp.UnixMilli(), b.Timestamp.UnixMilli())
	})

	type inputEvent struct {
		Timestamp int64  `json:"timestamp"`
		Message   string `json:"message"`
	}

	batch := make([]inputEvent, len(sorted))
	for i := range sorted {
		// CloudWatch Logs refuses a request that is not valid UTF-8, which
		// would lose the whole batch for one bad line, so each run of bad bytes
		// is written as one U+FFFD.
		message := strings.ToValidUTF8(sorted[i].Message, "\uFFFD")
		batch[i] = inputEvent{Timestamp: sorted[i].Timestamp.UnixMilli(), Message: message}
	}

	put := map[string]any{keyGroup: group, keyStream: stream, "logEvents": batch}

	kind, err := s.call(ctx, account, region, "PutLogEvents", put)
	if kind != notFound {
		return err
	}

	kind, err = s.call(ctx, account, region, "CreateLogGroup", map[string]any{keyGroup: group})
	if err != nil && kind != alreadyExists {
		return err
	}

	kind, err = s.call(ctx, account, region, "CreateLogStream",
		map[string]any{keyGroup: group, keyStream: stream})
	if err != nil && kind != alreadyExists {
		return err
	}

	_, err = s.call(ctx, account, region, "PutLogEvents", put)

	return err
}

// call sends one operation. A failure answer returns its error type with an
// error that wraps ErrRejected.
func (s *Sink) call(ctx context.Context, account, region, operation string, body any) (string, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("encode %s: %w", operation, err)
	}

	resp, err := s.client.Do(ctx, inproc.Call{
		Account: account, Region: region, Service: service, Target: targetPrefix + operation,
		ContentType: contentType, Body: payload,
	})
	if err != nil {
		return "", fmt.Errorf("logs %s: %w", operation, err)
	}

	if resp.OK() {
		return "", nil
	}

	var failure struct {
		Type    string `json:"__type"`
		Message string `json:"message"`
	}

	_ = json.Unmarshal(resp.Body, &failure)

	kind := failure.Type
	if i := strings.LastIndexByte(kind, '#'); i >= 0 {
		kind = kind[i+1:]
	}

	return kind, fmt.Errorf("%w: %s answered %d %s: %s", ErrRejected, operation, resp.Status, kind, failure.Message)
}
