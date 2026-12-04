package logs_test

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
	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/stretchr/testify/require"
)

// logsName is the name the engine keys the state of CloudWatch Logs by.
const logsName = "logs"

// obj is a json object of a request.
type obj = map[string]any

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))

	m.Run()
}

// handlerFor is the gateway in front of p alone, telling eng about every
// change. A nil eng is told nothing.
func handlerFor(tb testing.TB, p *logs.Provider, eng gateway.Dirtier) http.Handler {
	tb.Helper()

	settings := func() gateway.Settings { return gateway.Settings{Listen: []string{"0.0.0.0:4566"}} }

	g, err := gateway.New(settings, []service.Registration{p.Registration()}, nil, eng)
	require.NoError(tb, err)

	return g.Handler()
}

// client calls one gateway that serves a provider.
type client struct {
	t   *testing.T
	url string
	// region is the region of the credential scope; empty is us-east-1.
	region string
}

func newClient(t *testing.T, p *logs.Provider) *client {
	t.Helper()

	return clientWith(t, p, nil)
}

// clientWith is newClient with eng told about every change.
func clientWith(t *testing.T, p *logs.Provider, eng gateway.Dirtier) *client {
	t.Helper()

	server := httptest.NewServer(handlerFor(t, p, eng))
	t.Cleanup(server.Close)

	return &client{t: t, url: server.URL}
}

// startEngine loads CloudWatch Logs from dir through an engine that writes
// format, and returns the engine and a client of the loaded provider.
func startEngine(t *testing.T, dir string, format persist.Format) (*persist.Engine, *client) {
	t.Helper()

	eng := persist.New(persist.Config{
		PersistVarSet: true, BaseDir: dir, Frequency: time.Hour, Formats: []persist.Format{format},
		MountDetector: func(string) bool { return false },
	})

	p := logs.New()
	eng.Register(logsName, p.Registration().Persist)
	require.NoError(t, eng.Load(t.Context()))

	return eng, clientWith(t, p, eng)
}

// call sends one json 1.1 call and returns the status and the decoded body.
func (c *client) call(op string, body any) (int, map[string]any) {
	c.t.Helper()

	payload, err := json.Marshal(body)
	require.NoError(c.t, err)

	return c.raw(op, payload)
}

// raw is call with the body sent as it is, so it may hold what encoding/json
// would rewrite, such as a byte that is not valid UTF-8.
func (c *client) raw(op string, payload []byte) (int, map[string]any) {
	c.t.Helper()

	req, err := http.NewRequestWithContext(c.t.Context(), http.MethodPost, c.url+"/", bytes.NewReader(payload))
	require.NoError(c.t, err)

	region := c.region
	if region == "" {
		region = "us-east-1"
	}

	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "Logs_20140328."+op)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/"+region+"/logs/aws4_request, "+
		"SignedHeaders=host, Signature=x")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)

	defer func() { require.NoError(c.t, resp.Body.Close()) }()

	raw, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)

	out := map[string]any{}
	if len(raw) > 0 {
		require.NoError(c.t, json.Unmarshal(raw, &out), string(raw))
	}

	return resp.StatusCode, out
}

// ok sends a call that must succeed.
func (c *client) ok(op string, body any) map[string]any {
	c.t.Helper()

	status, out := c.call(op, body)
	require.Equal(c.t, http.StatusOK, status, "%s: %v", op, out)

	return out
}

// fail sends a call that must fail with 400, code and message. An empty
// message is not checked.
func (c *client) fail(op string, body any, code, message string) {
	c.t.Helper()

	got, out := c.call(op, body)
	require.Equal(c.t, http.StatusBadRequest, got, "%s: %v", op, out)
	require.Equal(c.t, code, out["__type"], "%s: %v", op, out)

	if message != "" {
		require.Equal(c.t, message, out[kMessage], "%s: %v", op, out)
	}
}

// group creates a log group with one stream.
func (c *client) group(group, stream string) {
	c.t.Helper()

	c.ok("CreateLogGroup", obj{kLogGroupName: group})
	c.ok("CreateLogStream", obj{kLogGroupName: group, kLogStreamName: stream})
}

// put appends events, given as timestamp and message pairs, to a stream.
func (c *client) put(group, stream string, events ...any) map[string]any {
	c.t.Helper()

	batch := make([]obj, 0, len(events)/2)
	for i := 0; i+1 < len(events); i += 2 {
		batch = append(batch, obj{kTimestamp: events[i], kMessage: events[i+1]})
	}

	return c.ok("PutLogEvents", obj{kLogGroupName: group, kLogStreamName: stream, kLogEvents: batch})
}

// list returns the objects of a list member.
func list(t *testing.T, out map[string]any, member string) []map[string]any {
	t.Helper()

	raw, ok := out[member].([]any)
	require.True(t, ok, "%s is not a list: %v", member, out)

	items := make([]map[string]any, len(raw))
	for i, item := range raw {
		items[i], ok = item.(map[string]any)
		require.True(t, ok)
	}

	return items
}

// field returns one member of each object.
func field(items []map[string]any, member string) []any {
	values := make([]any, len(items))
	for i, item := range items {
		values[i] = item[member]
	}

	return values
}

// now is the clock in milliseconds, as a json number decodes.
func now() float64 {
	return float64(time.Now().UnixMilli())
}
