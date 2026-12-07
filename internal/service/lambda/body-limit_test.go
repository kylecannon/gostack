package lambda_test

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withLimits sets the request body limits as start-up does: maxBody, the raised
// cap, and the in-flight bound, which SetInFlight fits to maxBody, with the
// raised bound beside it. It puts the defaults back when the test ends.
func withLimits(t *testing.T, maxBody, raised, bound int64) {
	t.Helper()

	protocol.SetMaxBody(maxBody)
	protocol.SetRaisedBody(raised)
	protocol.SetInFlight(bound)
	t.Cleanup(func() {
		protocol.SetInFlight(0)
		protocol.SetRaisedBody(0)
		protocol.SetMaxBody(protocol.DefaultMaxBody)
	})
}

// randomZip is a zip archive of a file of n random bytes, which do not
// compress, so the archive is a little over n bytes.
func randomZip(t testing.TB, n int) []byte {
	t.Helper()

	b := make([]byte, n)
	_, _ = rand.Read(b)

	return zipOf(t, string(b))
}

// held is what the bodies in flight hold of the in-flight and raised bounds
// now.
func held() int64 {
	_, h := protocol.InFlight()
	_, raised := protocol.RaisedInFlight()

	return h + raised
}

// TestBodyOverLimit: a body over GOSTACK_MAX_REQUEST_BODY to a Lambda
// operation that carries no zip is answered 413 RequestEntityTooLarge, naming
// the variable, as a json service's is, never as a body that does not parse.
func TestBodyOverLimit(t *testing.T) {
	withLimits(t, 1<<10, 4<<10, 0)

	_, c := newProvider(t, time.Hour)
	c.create("fn", zipOf(t, "x"), nil)

	c.fail(http.StatusRequestEntityTooLarge, http.MethodPut, functionsPath+"/fn/configuration",
		obj{fieldEnvironment: obj{fieldVariables: obj{"k": strings.Repeat("v", 2<<10)}}},
		"RequestEntityTooLarge", protocol.BodyTooLarge().Message)
}

// zipLimit is the CreateFunction and UpdateFunctionCode cap the small-scale
// tests raise to, four times their GOSTACK_MAX_REQUEST_BODY.
const (
	smallMaxBody = 256 << 10
	zipLimit     = 1 << 20
)

// TestZipCallsTakeTheirOwnCap: CreateFunction and UpdateFunctionCode take a
// body past GOSTACK_MAX_REQUEST_BODY up to their own cap, and, with the heap
// room to raise it, answer one past it, stated or not, with LocalStack's
// RequestEntityTooLargeException naming the operation. Every other operation keeps GOSTACK_MAX_REQUEST_BODY, and the
// bound is empty once each call is answered.
func TestZipCallsTakeTheirOwnCap(t *testing.T) {
	withLimits(t, smallMaxBody, zipLimit, 1)

	p, c := newProvider(t, time.Hour)
	lambda.SetRequestLimit(p, zipLimit)

	within := randomZip(t, 600<<10) // about 800 KiB as base64
	c.create("fn", within, nil)
	assert.Zero(t, held())

	c.active("fn")
	c.ok(http.StatusOK, http.MethodPut, functionsPath+"/fn/code", obj{fieldZipFile: within})
	assert.Zero(t, held())

	over := randomZip(t, 900<<10) // about 1.2 MiB as base64
	createOver := "Request must be smaller than " + strconv.Itoa(zipLimit) + " bytes for the CreateFunction operation"
	c.fail(http.StatusRequestEntityTooLarge, http.MethodPost, functionsPath, zipBody("big", over),
		"RequestEntityTooLargeException", createOver)

	c.active("fn")
	c.fail(http.StatusRequestEntityTooLarge, http.MethodPut, functionsPath+"/fn/code", obj{fieldZipFile: over},
		"RequestEntityTooLargeException",
		"Request must be smaller than "+strconv.Itoa(zipLimit)+" bytes for the UpdateFunctionCode operation")

	// gzip states no length, so the body is read up to the cap and answered
	// there.
	status, out := c.gzipCall(http.MethodPost, functionsPath, zipBody("big", over))
	assert.Equal(t, http.StatusRequestEntityTooLarge, status, "%v", out)
	assert.Equal(t, createOver, out["message"], "%v", out)

	status, out = c.gzipCall(http.MethodPost, functionsPath, zipBody("gz", within))
	assert.Equal(t, http.StatusCreated, status, "%v", out)

	c.fail(http.StatusRequestEntityTooLarge, http.MethodPut, functionsPath+"/fn/configuration",
		obj{fieldEnvironment: obj{fieldVariables: obj{"k": strings.Repeat("v", smallMaxBody)}}},
		"RequestEntityTooLarge", protocol.BodyTooLarge().Message)

	assert.Zero(t, held())
}

// TestUnstatedZipCallWithNoHeapRoom: under a memory cap that leaves no room
// for a raised body's claim, a gzip CreateFunction, which states no length and
// so claims the whole cap, is read as every call was before its cap was
// raised: one within GOSTACK_MAX_REQUEST_BODY creates its function, and one
// past it answers the 413 naming GOSTACK_MAX_REQUEST_BODY, not the memory
// refusal.
func TestUnstatedZipCallWithNoHeapRoom(t *testing.T) {
	withLimits(t, smallMaxBody, zipLimit, 1)

	bound, _ := protocol.InFlight()
	old := protocol.SetMemoryCap(bound + protocol.HeapSlack + 1)
	t.Cleanup(func() { protocol.SetMemoryCap(old) })

	_, c := newProvider(t, time.Hour)

	status, out := c.gzipCall(http.MethodPost, functionsPath, zipBody("small", randomZip(t, 1<<10)))
	assert.Equal(t, http.StatusCreated, status, "%v", out)

	status, out = c.gzipCall(http.MethodPost, functionsPath, zipBody("big", randomZip(t, smallMaxBody)))
	assert.Equal(t, http.StatusRequestEntityTooLarge, status, "%v", out)
	assert.Equal(t, protocol.BodyTooLarge().Message, out["message"], "%v", out)

	assert.Zero(t, held())
}

// TestOversizedZipAnswersZippedSize is LocalStack's
// test_oversized_zipped_create_lambda at its own sizes, under the limits
// start-up sets by default: a zip one byte over 52,428,800 bytes, about 70 MB
// as base64 json, is read past GOSTACK_MAX_REQUEST_BODY and answered with
// LocalStack's 413, and a 20 MiB zip, past GOSTACK_MAX_REQUEST_BODY as
// base64, creates its function.
func TestOversizedZipAnswersZippedSize(t *testing.T) {
	if testing.Short() {
		t.Skip("sends a 70 MB body")
	}

	p, c := newProvider(t, time.Hour)
	withLimits(t, protocol.DefaultMaxBody, p.Registration().RaisedBody, protocol.DefaultInFlight)

	c.fail(http.StatusRequestEntityTooLarge, http.MethodPost, functionsPath,
		zipBody("over", make([]byte, 52_428_801)),
		"RequestEntityTooLargeException", "Zipped size must be smaller than 52428800 bytes")
	assert.Zero(t, held())

	c.create("large", randomZip(t, 20<<20), nil)
	assert.Zero(t, held())
}

// TestConcurrentZipCallsStayInTheBound: CreateFunction bodies past
// GOSTACK_MAX_REQUEST_BODY sent at once never hold more than the raised bound
// between them, and nothing of the in-flight bound, which stays at two bodies
// at GOSTACK_MAX_REQUEST_BODY; each is created or throttled, and both bounds
// are empty once all are answered.
func TestConcurrentZipCallsStayInTheBound(t *testing.T) {
	withLimits(t, smallMaxBody, zipLimit, 1)

	p, c := newProvider(t, time.Hour)
	lambda.SetRequestLimit(p, zipLimit)

	bound, _ := protocol.InFlight()
	require.Equal(t, int64(2*(smallMaxBody+1)), bound, "the in-flight bound is not raised")

	raised, _ := protocol.RaisedInFlight()
	require.Equal(t, int64(2*(zipLimit+1)), raised, "the raised bound fits a body at the raised cap")

	code := randomZip(t, 600<<10)

	var most, ordinary atomic.Int64

	stop := make(chan struct{})
	sampled := make(chan struct{})

	go func() {
		defer close(sampled)

		for {
			select {
			case <-stop:
				return
			default:
			}

			if _, h := protocol.RaisedInFlight(); h > most.Load() {
				most.Store(h)
			}

			if _, h := protocol.InFlight(); h > ordinary.Load() {
				ordinary.Store(h)
			}
		}
	}()

	const callers = 6

	var (
		wg      sync.WaitGroup
		created atomic.Int32
	)

	for i := range callers {
		wg.Go(func() {
			status, out := c.call(http.MethodPost, functionsPath, zipBody("fn"+strconv.Itoa(i), code))
			switch status {
			case http.StatusCreated:
				created.Add(1)
			default:
				assert.Equal(t, "ThrottlingException", out["__type"], "status %d: %v", status, out)
			}
		})
	}

	wg.Wait()
	close(stop)
	<-sampled

	assert.Positive(t, created.Load())
	assert.LessOrEqual(t, most.Load(), raised)
	assert.Greater(t, most.Load(), int64(smallMaxBody), "a body is charged past GOSTACK_MAX_REQUEST_BODY")
	assert.Zero(t, ordinary.Load(), "no zip body is charged to the in-flight bound")
	assert.Zero(t, held())
}

// TestUpdateFunctionCodeTakesTheLargerCap: LocalStack does not limit
// UpdateFunctionCode, so with no GOSTACK_MAX_REQUEST_BODY it takes a body past
// the CreateFunction cap, and with one past that cap it takes a body up to it
// and answers one past it as any other call over GOSTACK_MAX_REQUEST_BODY.
// CreateFunction keeps its own cap under both, stated or not.
func TestUpdateFunctionCodeTakesTheLargerCap(t *testing.T) {
	over := randomZip(t, 900<<10) // about 1.2 MiB as base64
	createOver := "Request must be smaller than " + strconv.Itoa(zipLimit) + " bytes for the CreateFunction operation"

	for _, maxBody := range []int64{0, 2 * zipLimit} {
		withLimits(t, maxBody, zipLimit, 1)

		p, c := newProvider(t, time.Hour)
		lambda.SetRequestLimit(p, zipLimit)

		c.create("fn", zipOf(t, "x"), nil)
		c.active("fn")
		c.ok(http.StatusOK, http.MethodPut, functionsPath+"/fn/code", obj{fieldZipFile: over})

		c.active("fn")

		status, out := c.gzipCall(http.MethodPut, functionsPath+"/fn/code", obj{fieldZipFile: over})
		assert.Equal(t, http.StatusOK, status, "max body %d: %v", maxBody, out)

		c.fail(http.StatusRequestEntityTooLarge, http.MethodPost, functionsPath, zipBody("big", over),
			"RequestEntityTooLargeException", createOver)

		status, out = c.gzipCall(http.MethodPost, functionsPath, zipBody("big", over))
		assert.Equal(t, http.StatusRequestEntityTooLarge, status, "max body %d: %v", maxBody, out)
		assert.Equal(t, createOver, out["message"], "max body %d: %v", maxBody, out)

		if maxBody > 0 {
			c.active("fn")
			c.fail(http.StatusRequestEntityTooLarge, http.MethodPut, functionsPath+"/fn/code",
				obj{fieldZipFile: randomZip(t, 1600<<10)}, // about 2.1 MiB as base64
				"RequestEntityTooLarge", protocol.BodyTooLarge().Message)
		}

		assert.Zero(t, held())
	}
}

// TestZipCapFollowsTheRoute: the operation the generated router names decides
// the cap, not the path's shape: UpdateAlias on an alias named "code" keeps
// GOSTACK_MAX_REQUEST_BODY, and CreateFunction at its path with a trailing
// slash takes the raised cap.
func TestZipCapFollowsTheRoute(t *testing.T) {
	withLimits(t, smallMaxBody, zipLimit, 1)

	p, c := newProvider(t, time.Hour)
	lambda.SetRequestLimit(p, zipLimit)

	c.create("fn", zipOf(t, "x"), nil)

	c.fail(http.StatusRequestEntityTooLarge, http.MethodPut, functionsPath+"/fn/aliases/code",
		obj{"Description": strings.Repeat("d", smallMaxBody)},
		"RequestEntityTooLarge", protocol.BodyTooLarge().Message)

	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/", zipBody("slash", randomZip(t, 600<<10)))
	assert.Zero(t, held())
}

// gzipCall sends body as gzip-encoded json, which states no length once the
// gateway decodes it, and returns the status and the decoded answer.
func (c *client) gzipCall(method, path string, body any) (int, obj) {
	c.t.Helper()

	raw, err := json.Marshal(body)
	require.NoError(c.t, err)

	var zipped bytes.Buffer

	zw := gzip.NewWriter(&zipped)
	_, err = zw.Write(raw)
	require.NoError(c.t, err)
	require.NoError(c.t, zw.Close())

	req, err := http.NewRequestWithContext(c.t.Context(), method, c.url+path, &zipped)
	require.NoError(c.t, err)

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/lambda/aws4_request, "+
		"SignedHeaders=host, Signature=x")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)

	defer func() { require.NoError(c.t, resp.Body.Close()) }()

	answer, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)

	out := obj{}
	if len(answer) > 0 {
		require.NoError(c.t, json.Unmarshal(answer, &out), string(answer))
	}

	return resp.StatusCode, out
}

// TestURLBodyOverLimit: a function URL's body over GOSTACK_MAX_REQUEST_BODY
// is answered 413 before the function runs, gzip-encoded or not, as every
// other buffered body is.
func TestURLBodyOverLimit(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, time.Minute)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")
	created := c.ok(http.StatusCreated, http.MethodPost, urlPath+"fn/url", obj{fieldAuthType: authNone})
	fnURL, _ := created["FunctionUrl"].(string)

	old := protocol.MaxBody()
	protocol.SetMaxBody(1 << 10)
	t.Cleanup(func() { protocol.SetMaxBody(old) })

	got := c.callURL(http.MethodPost, fnURL, "/", "text/plain", strings.Repeat("a", 4<<10))
	assert.Equal(t, http.StatusRequestEntityTooLarge, got.status, got.body)
	assert.Contains(t, got.body, "RequestEntityTooLarge")

	var zipped bytes.Buffer

	zw := gzip.NewWriter(&zipped)
	_, err := zw.Write(make([]byte, 64<<10))
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	got = c.callURL(http.MethodPost, fnURL, "/", "text/plain", zipped.String(), "Content-Encoding", "gzip")
	assert.Equal(t, http.StatusRequestEntityTooLarge, got.status, got.body)

	assert.Zero(t, invocations(fake), "no body over the cap reaches the function")

	got = c.callURL(http.MethodPost, fnURL, "/", "text/plain", strings.Repeat("a", 1<<10))
	assert.Equal(t, http.StatusOK, got.status, "a body at the cap runs: %s", got.body)
}
