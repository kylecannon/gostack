package lambda_test

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBodyOverLimit: a CreateFunction body over GOSTACK_MAX_REQUEST_BODY is
// answered 413 RequestEntityTooLarge, naming the variable, as a json
// service's is, never as a body that does not parse.
func TestBodyOverLimit(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	old := protocol.MaxBody()
	protocol.SetMaxBody(1 << 10)
	t.Cleanup(func() { protocol.SetMaxBody(old) })

	c.fail(http.StatusRequestEntityTooLarge, http.MethodPost, functionsPath,
		zipBody("big", make([]byte, 4<<10)), "RequestEntityTooLarge", protocol.BodyTooLarge().Message)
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
