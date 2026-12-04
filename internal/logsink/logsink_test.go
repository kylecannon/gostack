package logsink_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/logsink"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/stretchr/testify/require"
)

const (
	msgStart = "START"
	msgInit  = "init"
	msgEnd   = "END"
	account  = "000000000000"
	region   = "us-east-1"
	group    = "/aws/lambda/fn"

	keyGroup  = "logGroupName"
	keyStream = "logStreamName"
)

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))

	m.Run()
}

// gatewayOf is the gateway in front of CloudWatch Logs alone.
func gatewayOf(t *testing.T) http.Handler {
	t.Helper()

	settings := func() gateway.Settings { return gateway.Settings{Listen: []string{"0.0.0.0:4566"}} }

	g, err := gateway.New(settings, []service.Registration{logs.New().Registration()}, nil, nil)
	require.NoError(t, err)

	return g.Handler()
}

// read calls op as an outside client of the gateway would and returns the
// decoded answer, which must be a 200.
func read(t *testing.T, url, op string, body map[string]any) map[string]any {
	t.Helper()

	payload, err := json.Marshal(body)
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(payload))
	require.NoError(t, err)

	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "Logs_20140328."+op)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+account+"/20240101/"+region+
		"/logs/aws4_request, SignedHeaders=host, Signature=x")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	defer func() { require.NoError(t, resp.Body.Close()) }()

	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(raw))

	out := map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &out))

	return out
}

func messages(t *testing.T, out map[string]any) []any {
	t.Helper()

	events, ok := out["events"].([]any)
	require.True(t, ok, "%v", out)

	got := make([]any, len(events))
	for i, e := range events {
		event, ok := e.(map[string]any)
		require.True(t, ok, "%v", e)
		got[i] = event["message"]
	}

	return got
}

// TestPutCreatesGroupAndStream writes through the sink to a group that does
// not exist, then to a new stream of it, and reads the events back as an
// outside client: the sink went through the gateway, so they are there.
func TestPutCreatesGroupAndStream(t *testing.T) {
	h := gatewayOf(t)
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)

	sink := logsink.New()
	sink.Bind(h)

	at := time.Now().Add(-time.Minute)

	require.NoError(t, sink.Put(t.Context(), account, region, group, "first", []logsink.Event{
		{Timestamp: at.Add(time.Millisecond), Message: msgStart},
		{Timestamp: at, Message: msgInit},
	}))
	require.NoError(t, sink.Put(t.Context(), account, region, group, "first", []logsink.Event{
		{Timestamp: at.Add(2 * time.Millisecond), Message: msgEnd},
	}))
	require.NoError(t, sink.Put(t.Context(), account, region, group, "second", []logsink.Event{
		{Timestamp: at.Add(3 * time.Millisecond), Message: "other"},
	}))
	require.NoError(t, sink.Put(t.Context(), account, region, group, "second", nil))

	out := read(t, server.URL, "GetLogEvents",
		map[string]any{keyGroup: group, keyStream: "first", "startFromHead": true})
	require.Equal(t, []any{msgInit, msgStart, msgEnd}, messages(t, out), "the sink sends a batch in timestamp order")

	out = read(t, server.URL, "FilterLogEvents", map[string]any{keyGroup: group})
	require.Equal(t, []any{msgInit, msgStart, msgEnd, "other"}, messages(t, out))
}

// TestPutKeepsInvalidUTF8 writes a batch with a line that is not valid UTF-8
// next to good ones: the bad bytes arrive as U+FFFD and the batch is kept.
func TestPutKeepsInvalidUTF8(t *testing.T) {
	h := gatewayOf(t)
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)

	sink := logsink.New()
	sink.Bind(h)

	at := time.Now().Add(-time.Minute)

	require.NoError(t, sink.Put(t.Context(), account, region, group, "s", []logsink.Event{
		{Timestamp: at, Message: msgStart},
		{Timestamp: at.Add(time.Millisecond), Message: "bad \xff\xfe byte \xe2\x82"},
		{Timestamp: at.Add(2 * time.Millisecond), Message: msgEnd},
	}))

	out := read(t, server.URL, "GetLogEvents",
		map[string]any{keyGroup: group, keyStream: "s", "startFromHead": true})
	require.Equal(t, []any{msgStart, "bad \uFFFD byte \uFFFD", msgEnd}, messages(t, out))
}

// TestPutFailures checks a sink that is not bound and a write CloudWatch Logs
// refuses.
func TestPutFailures(t *testing.T) {
	event := []logsink.Event{{Timestamp: time.Now(), Message: "x"}}

	err := logsink.New().Put(t.Context(), account, region, group, "s", event)
	require.ErrorIs(t, err, inproc.ErrNotBound)

	sink := logsink.New()
	sink.Bind(gatewayOf(t))

	err = sink.Put(t.Context(), account, region, "bad name!", "s", event)
	require.ErrorIs(t, err, logsink.ErrRejected)
	require.ErrorContains(t, err, "InvalidParameterException")
}
