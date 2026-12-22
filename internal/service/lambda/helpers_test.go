package lambda_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/blob"
	"github.com/kylecannon/gostack/internal/container"
	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/require"
)

// role is a role ARN Lambda takes.
const role = "arn:aws:iam::000000000000:role/lambda-role"

// runtimePython is the runtime the tests' functions name.
const runtimePython = "python3.12"

// listenAddr is the address the test gateways say they listen on.
const listenAddr = "0.0.0.0:4566"

// functionsPath is the path of CreateFunction and ListFunctions.
const functionsPath = "/2015-03-31/functions"

// obj is a json object of a request or a response.
type obj = map[string]any

// aliasLive is the alias the tests create.
const aliasLive = "live"

// teamTags are the tags the tests give a function.
var teamTags = obj{"team": "a"}

// member is the object o holds under key.
func member(t testing.TB, o obj, key string) obj {
	t.Helper()

	m, ok := o[key].(obj)
	require.True(t, ok, "%s is not an object: %v", key, o[key])

	return m
}

// The members of a request or a response the tests name most.
const (
	fieldCode            = "Code"
	fieldDescription     = "Description"
	fieldFunctionName    = "FunctionName"
	fieldFunctionVersion = "FunctionVersion"
	fieldHandler         = "Handler"
	fieldImageURI        = "ImageUri"
	fieldName            = "Name"
	fieldRole            = "Role"
	fieldTimeout         = "Timeout"
	fieldTags            = "Tags"
	fieldLayers          = "Layers"
	fieldAction          = "Action"
	fieldZipFile         = "ZipFile"
	fieldPublish         = "Publish"
	fieldRuntime         = "Runtime"
	fieldArchitectures   = "Architectures"
	fieldEphemeral       = "EphemeralStorage"
	fieldApplyOn         = "ApplyOn"
	fieldOptimization    = "OptimizationStatus"
	fieldPackageType     = "PackageType"
	fieldCommand         = "Command"
	fieldSize            = "Size"
	fieldSnapStart       = "SnapStart"
	fieldWorkingDir      = "WorkingDirectory"
)

// handlerIndex is the handler of the tests' Zip functions, and packageImage
// the PackageType of an Image function.
const (
	handlerIndex = "index.handler"
	packageImage = "Image"
)

// applyPublished is the SnapStart ApplyOn that optimizes published versions.
const applyPublished = "PublishedVersions"

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))

	m.Run()
}

// zipOf is a zip archive holding one file with body.
func zipOf(t testing.TB, body string) []byte {
	t.Helper()

	var buf bytes.Buffer

	z := zip.NewWriter(&buf)
	w, err := z.Create("index.py")
	require.NoError(t, err)
	_, err = w.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, z.Close())

	return buf.Bytes()
}

// trackedBlobs is a blob store that knows which blobs are live.
type trackedBlobs struct {
	blob.Store

	mu   sync.Mutex
	live map[string]bool
}

func newTrackedBlobs(t testing.TB) *trackedBlobs {
	t.Helper()

	return &trackedBlobs{Store: blob.NewEphemeral(t.TempDir()), live: map[string]bool{}}
}

func (b *trackedBlobs) Create() (blob.Writer, error) { //nolint:ireturn // implements blob.Store
	w, err := b.Store.Create()
	if err != nil {
		return nil, err //nolint:wrapcheck // the store's own error
	}

	return &trackedWriter{Writer: w, b: b}, nil
}

func (b *trackedBlobs) Remove(id string) error {
	b.mu.Lock()
	delete(b.live, id)
	b.mu.Unlock()

	return b.Store.Remove(id) //nolint:wrapcheck // the store's own error
}

// count is the number of live blobs.
func (b *trackedBlobs) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()

	return len(b.live)
}

// ids is the live blobs.
func (b *trackedBlobs) ids() []string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return slices.Sorted(maps.Keys(b.live))
}

type trackedWriter struct {
	blob.Writer

	b *trackedBlobs
}

func (w *trackedWriter) Commit() (string, int64, error) {
	id, size, err := w.Writer.Commit()
	if err == nil {
		w.b.mu.Lock()
		w.b.live[id] = true
		w.b.mu.Unlock()
	}

	return id, size, err //nolint:wrapcheck // the store's own error
}

// client calls a gateway that serves one Lambda provider.
type client struct {
	t    testing.TB
	url  string
	host string
	p    *lambda.Provider
}

// newProvider is a Provider whose Code.Location URLs point at the server
// that serves it, with its host set once the server runs. The transitions
// take delay.
func newProvider(t testing.TB, delay time.Duration) (*lambda.Provider, *client) {
	t.Helper()

	c := &client{t: t}
	p := lambda.New(func() lambda.Settings { return lambda.Settings{Host: c.host} }, func(string) {})
	lambda.SetTransitionDelay(p, delay)
	lambda.SetConnect(p, func(context.Context) (lambda.Engine, error) { return nil, container.ErrUnavailable })

	t.Cleanup(func() { p.Close(t.Context()) })

	c.p = p
	c.serve(nil)

	return p, c
}

// serve starts the gateway in front of c.p.
func (c *client) serve(eng gateway.Dirtier) {
	settings := func() gateway.Settings { return gateway.Settings{Listen: []string{listenAddr}} }

	g, err := gateway.New(settings, []service.Registration{c.p.Registration()}, nil, eng)
	require.NoError(c.t, err)

	server := httptest.NewServer(g.Handler())
	c.t.Cleanup(server.Close)

	u, err := url.Parse(server.URL)
	require.NoError(c.t, err)

	c.url, c.host = server.URL, u.Host
}

// call sends one rest-json call and returns the status and the decoded body.
func (c *client) call(method, path string, body any) (int, obj) {
	c.t.Helper()

	var payload io.Reader = http.NoBody

	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(c.t, err)

		payload = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(c.t.Context(), method, c.url+path, payload)
	require.NoError(c.t, err)

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/lambda/aws4_request, "+
		"SignedHeaders=host, Signature=x")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)

	defer func() { require.NoError(c.t, resp.Body.Close()) }()

	raw, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)

	out := obj{}
	if len(raw) > 0 {
		require.NoError(c.t, json.Unmarshal(raw, &out), string(raw))
	}

	return resp.StatusCode, out
}

// ok sends a call that must answer status.
func (c *client) ok(status int, method, path string, body any) obj {
	c.t.Helper()

	got, out := c.call(method, path, body)
	require.Equal(c.t, status, got, "%s %s: %v", method, path, out)

	return out
}

// fail sends a call that must fail with status, the error code and message.
func (c *client) fail(status int, method, path string, body any, code, message string) obj {
	c.t.Helper()

	got, out := c.call(method, path, body)
	require.Equal(c.t, status, got, "%s %s: %v", method, path, out)
	require.Contains(c.t, []any{code, nil}, out["__type"], "%v", out)

	msg := out["message"]
	if msg == nil {
		msg = out["Message"]
	}

	require.Equal(c.t, message, msg, "%v", out)

	return out
}

// zipBody is a CreateFunction body for a Zip function holding code.
func zipBody(name string, code []byte) obj {
	return obj{
		fieldFunctionName: name, fieldRuntime: runtimePython, fieldRole: role, fieldHandler: handlerIndex,
		fieldCode: obj{fieldZipFile: code},
	}
}

// create creates a Zip function holding code.
func (c *client) create(name string, code []byte, extra obj) obj {
	c.t.Helper()

	body := zipBody(name, code)
	maps.Copy(body, extra)

	return c.ok(http.StatusCreated, http.MethodPost, functionsPath, body)
}

// active ends every armed transition now, as its timer would, and requires
// $LATEST to be Active with its update Successful. A test whose provider
// waits an hour never sees a transition end on its own, so what it reads
// between two calls is what the calls left.
func (c *client) active(name string) obj {
	c.t.Helper()

	lambda.SettleAll(c.p)

	out := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/"+name+"/configuration", nil)
	require.Equal(c.t, "Active", out["State"])
	require.Equal(c.t, "Successful", out["LastUpdateStatus"])

	return out
}

// download fetches a Code.Location and returns the status and the body.
func (c *client) download(location string) (int, []byte) {
	c.t.Helper()

	req, err := http.NewRequestWithContext(c.t.Context(), http.MethodGet, location, http.NoBody)
	require.NoError(c.t, err)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)

	defer func() { require.NoError(c.t, resp.Body.Close()) }()

	body, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)

	return resp.StatusCode, body
}

// location is the Code.Location of a GetFunction answer.
func location(t testing.TB, got obj) string {
	t.Helper()

	code := member(t, got, fieldCode)

	loc, ok := code["Location"].(string)
	require.True(t, ok, "%v", code)

	return loc
}
