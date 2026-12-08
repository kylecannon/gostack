package lambda_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/kylecannon/gostack/internal/protocol/eventstream"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// streamed is an InvokeWithResponseStream's answer, its events decoded.
type streamed struct {
	status int
	header http.Header
	body   []byte
	events []eventstream.Message
}

// post calls path with body and the headers given as name, value pairs.
func (c *client) post(path string, body []byte, headers ...string) (int, http.Header, []byte) {
	c.t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, c.url+path, bytes.NewReader(body))
	require.NoError(c.t, err)

	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/lambda/aws4_request, "+
		"SignedHeaders=host, Signature=x")

	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}

	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)

	defer func() { _ = resp.Body.Close() }()

	got, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)

	return resp.StatusCode, resp.Header, got
}

// invokeStream calls InvokeWithResponseStream on name with payload.
func (c *client) invokeStream(name, payload string, headers ...string) streamed {
	c.t.Helper()

	status, header, body := c.post("/2021-11-15/functions/"+name+"/response-streaming-invocations",
		[]byte(payload), headers...)

	out := streamed{status: status, header: header, body: body}

	if header.Get("Content-Type") == eventstream.ContentType {
		events, err := eventstream.Decode(bytes.NewReader(body))
		require.NoError(c.t, err)

		out.events = events
	}

	return out
}

// TestInvokeWithResponseStream: the payload comes back as a PayloadChunk
// event, then an InvokeComplete, under the event stream Content-Type, with
// the executed version and the log tail when LogType is Tail.
func TestInvokeWithResponseStream(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	got := c.invokeStream("fn", `{"hello":"world"}`, "X-Amz-Log-Type", "Tail")
	require.Equal(t, http.StatusOK, got.status, string(got.body))
	assert.Equal(t, "$LATEST", got.header.Get("X-Amz-Executed-Version"))
	require.Len(t, got.events, 2)

	assert.Equal(t, "PayloadChunk", got.events[0].Header(":event-type"))
	assert.Equal(t, "event", got.events[0].Header(":message-type"))
	assert.JSONEq(t, `{"hello":"world"}`, string(got.events[0].Payload))

	assert.Equal(t, "InvokeComplete", got.events[1].Header(":event-type"))
	assert.Equal(t, "application/json", got.events[1].Header(":content-type"))

	var complete struct {
		ErrorCode string `json:"ErrorCode"`
		LogResult string `json:"LogResult"`
	}
	require.NoError(t, json.Unmarshal(got.events[1].Payload, &complete))
	assert.Empty(t, complete.ErrorCode)

	tail, err := base64.StdEncoding.DecodeString(complete.LogResult)
	require.NoError(t, err)
	assert.Contains(t, string(tail), `print {"hello":"world"}`)
}

// TestInvokeWithResponseStreamTooLarge: with
// LAMBDA_LIMITS_MAX_FUNCTION_PAYLOAD_SIZE_BYTES raised past the event
// stream's 24 MiB, a result over it answers an internal error rather than a
// message a client refuses.
func TestInvokeWithResponseStreamTooLarge(t *testing.T) {
	fake := newFakeEngine()
	fake.response = []byte(`"` + strings.Repeat("a", eventstream.MaxPayload) + `"`)

	_, c, _ := newInvokerTuned(t, fake, time.Hour, func(s *lambda.Settings) { s.MaxPayloadSize = 30 << 20 })

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	got := c.invokeStream("fn", `{}`)
	assert.Equal(t, http.StatusInternalServerError, got.status)
	assert.Contains(t, string(got.body[:min(len(got.body), 256)]), "InternalError")
	assert.Contains(t, string(got.body[:min(len(got.body), 256)]), eventstream.ErrTooLarge.Error())
}

// TestInvokeWithResponseStreamError: a handler error sends no chunk; the
// InvokeComplete carries ErrorCode Unhandled and the error payload.
func TestInvokeWithResponseStreamError(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, time.Hour)

	c.create("bad", zipOf(t, "x"), nil)
	c.active("bad")

	got := c.invokeStream("bad", `{"fail":true}`)
	require.Equal(t, http.StatusOK, got.status, string(got.body))
	require.Len(t, got.events, 1)
	assert.Equal(t, "InvokeComplete", got.events[0].Header(":event-type"))

	var complete struct {
		ErrorCode    string  `json:"ErrorCode"`
		ErrorDetails string  `json:"ErrorDetails"`
		LogResult    *string `json:"LogResult"`
	}
	require.NoError(t, json.Unmarshal(got.events[0].Payload, &complete))
	assert.Equal(t, "Unhandled", complete.ErrorCode)
	assert.JSONEq(t, `{"errorMessage": "boom", "errorType": "ValueError"}`, complete.ErrorDetails)
	assert.Nil(t, complete.LogResult, "no tail without LogType Tail")
}

// TestInvokeWithResponseStreamRefusals: DryRun answers 204 without running,
// Event is not a streaming invocation type, and an unknown function answers
// a plain json error, not a stream.
func TestInvokeWithResponseStreamRefusals(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	dry := c.invokeStream("fn", `{}`, "X-Amz-Invocation-Type", "DryRun")
	assert.Equal(t, http.StatusNoContent, dry.status, string(dry.body))
	assert.Empty(t, dry.events)
	assert.Zero(t, fake.createdCount(), "DryRun runs nothing")

	event := c.invokeStream("fn", `{}`, "X-Amz-Invocation-Type", "Event")
	assert.Equal(t, http.StatusBadRequest, event.status)
	assert.Contains(t, string(event.body), "ValidationException")
	assert.Contains(t, string(event.body), "[RequestResponse, DryRun]")

	missing := c.invokeStream("nope", `{}`)
	assert.Equal(t, http.StatusNotFound, missing.status)
	assert.Contains(t, string(missing.body), "ResourceNotFoundException")
	assert.Empty(t, missing.events)
	assert.Empty(t, missing.header.Get("X-Amz-Executed-Version"))
}

// TestInvokeAsync: the deprecated InvokeAsync answers 202 and runs the
// function in the background with the request body as its event; an
// unknown function answers ResourceNotFoundException.
func TestInvokeAsync(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	status, _, body := c.post("/2014-11-13/functions/fn/invoke-async/", []byte(`{"async":"yes"}`))
	require.Equal(t, http.StatusAccepted, status, string(body))

	require.Eventually(t, func() bool {
		for _, line := range c.logLines("fn") {
			if strings.Contains(line, `print {"async":"yes"}`) {
				return true
			}
		}

		return false
	}, 10*time.Second, 10*time.Millisecond, "the event runs in the background")

	status, _, body = c.post("/2014-11-13/functions/nope/invoke-async/", []byte(`{}`))
	assert.Equal(t, http.StatusNotFound, status)
	assert.Contains(t, string(body), "ResourceNotFoundException")
}

// asyncPath is the InvokeAsync path of the function fn.
const asyncPath = "/2014-11-13/functions/fn/invoke-async/"

// TestInvokeAsyncBody: InvokeAsync's body is held to the cap Invoke's is,
// and one that does not read is answered as Invoke answers it; neither
// runs the function.
func TestInvokeAsyncBody(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	old := protocol.MaxBody()
	protocol.SetMaxBody(1 << 10)
	t.Cleanup(func() { protocol.SetMaxBody(old) })

	over := []byte(`"` + strings.Repeat("a", 4<<10) + `"`)

	status, _, body := c.post(asyncPath, over)
	assert.Equal(t, http.StatusRequestEntityTooLarge, status, string(body))
	assert.Contains(t, string(body), "RequestEntityTooLarge")

	broken := []byte("not gzip")
	wantStatus, _, want := c.post("/2015-03-31/functions/fn/invocations", broken, "Content-Encoding", "gzip")
	require.Equal(t, http.StatusBadRequest, wantStatus, string(want))

	status, _, body = c.post(asyncPath, broken, "Content-Encoding", "gzip")
	assert.Equal(t, wantStatus, status, string(body))
	assert.JSONEq(t, string(want), string(body), "the answer Invoke gives")
	assert.Contains(t, string(body), "SerializationException")

	lambda.WaitWork(p)
	assert.Zero(t, invocations(fake), "neither body runs the function")

	status, _, body = c.post(asyncPath, []byte(`"`+strings.Repeat("a", 1<<10-2)+`"`))
	assert.Equal(t, http.StatusAccepted, status, "a body at the cap runs: %s", body)
}

// TestInvokeAsyncDropsTrace: InvokeAsync does not pass the caller's
// X-Amzn-Trace-Id on, as its model says; the function runs under a new root.
func TestInvokeAsyncDropsTrace(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	status, _, body := c.post(asyncPath, []byte(`{}`),
		"X-Amzn-Trace-Id", "Root=1-3152b799-8954dae64eda91bc9a23a7e8;Parent=7fa8c0f79203be72;Sampled=1")
	require.Equal(t, http.StatusAccepted, status, string(body))

	lambda.WaitWork(p)

	traces := fake.tracesOf()
	require.Len(t, traces, 1)
	assert.Regexp(t, `^Root=1-[0-9a-f]{8}-[0-9a-f]{24};Parent=[0-9a-f]{16};Sampled=1$`, traces[0])
	assert.NotContains(t, traces[0], "3152b799")
}

// TestInvokeVariantsReachAnotherAccount: as Invoke, the streamed invoke and
// InvokeAsync take another account's function ARN, which a resource-based
// policy can grant, so a missing one is not found rather than denied.
func TestInvokeVariantsReachAnotherAccount(t *testing.T) {
	_, c := newInvoker(t, newFakeEngine(), time.Hour)

	other := "arn:aws:lambda:us-east-1:111111111111:function:elsewhere"

	for _, path := range []string{
		"/2021-11-15/functions/" + other + "/response-streaming-invocations",
		"/2014-11-13/functions/" + other + "/invoke-async/",
	} {
		status, _, body := c.post(path, []byte(`{}`))
		assert.Equal(t, http.StatusNotFound, status, path)
		assert.Contains(t, string(body), "Function not found: "+other+":$LATEST", path)
	}
}
