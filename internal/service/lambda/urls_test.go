package lambda_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// urlPath is the path of a function's URL configuration.
const urlPath = "/2021-10-31/functions/"

// The members of a URL configuration.
const (
	fieldAuthType   = "AuthType"
	fieldInvokeMode = "InvokeMode"
	authNone        = "NONE"
	// tagCustomURL is the tag whose value names a function's URL id.
	tagCustomURL = "_custom_id_"
)

// urlEventHTTP is the http member of a URL's event.
type urlEventHTTP struct {
	Method string `json:"method"`
	Path   string `json:"path"`
}

// urlEventContext is the requestContext member of a URL's event.
type urlEventContext struct {
	AccountID string       `json:"accountId"`
	APIID     string       `json:"apiId"`
	HTTP      urlEventHTTP `json:"http"`
}

// TestFunctionURLConfigs creates, reads, changes, lists and deletes the URLs
// of a function and of an alias, with LocalStack's refusals.
func TestFunctionURLConfigs(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	c.fail(http.StatusNotFound, http.MethodPost, urlPath+"nofn/url", obj{fieldAuthType: authNone},
		"ResourceNotFoundException", "Function does not exist")
	c.fail(http.StatusNotFound, http.MethodGet, urlPath+"nofn/url", nil,
		"ResourceNotFoundException", "The resource you requested does not exist.")
	c.fail(http.StatusNotFound, http.MethodGet, urlPath+"nofn/urls", nil,
		"ResourceNotFoundException", "Function does not exist")

	c.create("fn", zipOf(t, "return 1"), obj{fieldTags: obj{tagCustomURL: "my-id"}})
	c.active("fn")
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/versions", obj{})
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/aliases",
		obj{fieldName: aliasLive, fieldFunctionVersion: "1"})

	for _, q := range []string{"1", latestVersion} {
		c.fail(http.StatusBadRequest, http.MethodPost, urlPath+"fn/url?Qualifier="+url.QueryEscape(q),
			obj{fieldAuthType: authNone}, "ValidationException",
			"1 validation error detected: Value '"+q+"' at 'qualifier' failed to satisfy constraint: "+
				`Member must satisfy regular expression pattern: ((?!^\d+$)^[0-9a-zA-Z-_]+$)`)
	}

	c.fail(http.StatusNotFound, http.MethodPost, urlPath+"fn/url?Qualifier=nope", obj{fieldAuthType: authNone},
		"ResourceNotFoundException", "Function does not exist")
	c.fail(http.StatusBadRequest, http.MethodPost, urlPath+"fn/url", obj{fieldAuthType: authNone, fieldInvokeMode: "X"},
		"ValidationException", "1 validation error detected: Value 'X' at 'invokeMode' failed to satisfy "+
			"constraint: Member must satisfy enum value set: [RESPONSE_STREAM, BUFFERED]")

	created := c.ok(http.StatusCreated, http.MethodPost, urlPath+"fn/url", obj{fieldAuthType: authNone})
	assert.Equal(t, "http://my-id.lambda-url.us-east-1."+c.host+"/", created["FunctionUrl"])
	assert.Equal(t, arnPrefix+"fn", created["FunctionArn"])
	assert.NotContains(t, created, fieldInvokeMode)

	c.fail(http.StatusConflict, http.MethodPost, urlPath+"fn/url", obj{fieldAuthType: authNone},
		"ResourceConflictException", "Failed to create function url config for [functionArn = "+arnPrefix+
			"fn]. Error message:  FunctionUrlConfig exists for this Lambda function")

	aliased := c.ok(http.StatusCreated, http.MethodPost, urlPath+"fn/url?Qualifier=live",
		obj{fieldAuthType: "AWS_IAM", fieldInvokeMode: "BUFFERED"})
	assert.Equal(t, "http://my-id-live.lambda-url.us-east-1."+c.host+"/", aliased["FunctionUrl"])
	assert.Equal(t, arnPrefix+"fn:live", aliased["FunctionArn"])

	updated := c.ok(http.StatusOK, http.MethodPut, urlPath+"fn/url",
		obj{fieldInvokeMode: "RESPONSE_STREAM", "Cors": obj{"AllowOrigins": []string{"*"}}})
	assert.Equal(t, "RESPONSE_STREAM", updated[fieldInvokeMode])
	assert.Equal(t, "NONE", updated[fieldAuthType])
	assert.Equal(t, obj{"AllowOrigins": []any{"*"}}, updated["Cors"])

	kept := c.ok(http.StatusOK, http.MethodPut, urlPath+"fn/url", obj{})
	assert.Equal(t, "RESPONSE_STREAM", kept[fieldInvokeMode], "an update without InvokeMode keeps it")

	got := c.ok(http.StatusOK, http.MethodGet, urlPath+"fn/url", nil)
	assert.Equal(t, kept["LastModifiedTime"], got["LastModifiedTime"])

	listed := c.ok(http.StatusOK, http.MethodGet, urlPath+"fn/urls?MaxItems=1", nil)
	require.Len(t, listed["FunctionUrlConfigs"], 1)
	assert.Equal(t, arnPrefix+"fn:live", listed["NextMarker"])

	rest := c.ok(http.StatusOK, http.MethodGet, urlPath+"fn/urls?MaxItems=1&Marker="+
		url.QueryEscape(arnPrefix+"fn:live"), nil)
	require.Len(t, rest["FunctionUrlConfigs"], 1)
	assert.NotContains(t, rest, "NextMarker")

	// Deleting the function's URL leaves the alias's; deleting the alias
	// takes its URL.
	c.ok(http.StatusNoContent, http.MethodDelete, urlPath+"fn/url", nil)
	c.fail(http.StatusNotFound, http.MethodDelete, urlPath+"fn/url", nil,
		"ResourceNotFoundException", "The resource you requested does not exist.")
	c.ok(http.StatusOK, http.MethodGet, urlPath+"fn/url?Qualifier=live", nil)

	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/fn/aliases/live", nil)
	c.fail(http.StatusNotFound, http.MethodGet, urlPath+"fn/url?Qualifier=live", nil,
		"ResourceNotFoundException", "The resource you requested does not exist.")
}

// urlCall is a function URL's answer.
type urlCall struct {
	status int
	header http.Header
	body   string
}

// callURL sends a request to the function URL fnURL through c's server,
// with the URL's host and headers given as name, value pairs.
func (c *client) callURL(method, fnURL, path, contentType, body string, headers ...string) urlCall {
	c.t.Helper()

	u, err := url.Parse(fnURL)
	require.NoError(c.t, err)

	req, err := http.NewRequestWithContext(context.Background(), method, c.url+path, strings.NewReader(body))
	require.NoError(c.t, err)

	req.Host = u.Host
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}

	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)

	return urlCall{status: resp.StatusCode, header: resp.Header, body: string(raw)}
}

// TestFunctionURLInvoke calls a function through its URL: the function sees
// the call as LocalStack's event, and its result is the response.
func TestFunctionURLInvoke(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, time.Minute)

	c.create("fn", zipOf(t, "return 1"), nil)
	c.active("fn")
	created := c.ok(http.StatusCreated, http.MethodPost, urlPath+"fn/url", obj{fieldAuthType: authNone})
	fnURL, _ := created["FunctionUrl"].(string)

	// The fake answers the event it was given. With a body, that is an
	// object whose body is the request's and whose headers are the
	// request's: the answer is the body, with those headers.
	got := c.callURL(http.MethodPost, fnURL, "/a/b?q=1", "text/plain", "hello")
	require.Equal(t, http.StatusOK, got.status, got.body)
	assert.Equal(t, "hello", got.body)
	assert.Equal(t, "text/plain", got.header.Get("Content-Type"))
	assert.NotEmpty(t, got.header.Get("X-Amzn-Requestid"))

	// Without a body, the event has no body member, and the answer is the
	// whole event as compact JSON.
	got = c.callURL(http.MethodGet, fnURL, "/a/b?q=1&m=x&m=y", "", "")
	require.Equal(t, http.StatusOK, got.status, got.body)
	assert.NotContains(t, got.body, ", ", "the answer is compact JSON")
	assert.NotContains(t, got.body, `"body"`)

	var event struct {
		Version        string            `json:"version"`
		RawPath        string            `json:"rawPath"`
		RawQuery       string            `json:"rawQueryString"`
		Headers        map[string]string `json:"headers"`
		Query          map[string]string `json:"queryStringParameters"`
		Base64         bool              `json:"isBase64Encoded"`
		RequestContext urlEventContext   `json:"requestContext"`
	}
	require.NoError(t, json.Unmarshal([]byte(got.body), &event))
	assert.Equal(t, "2.0", event.Version)
	assert.Equal(t, "/a/b", event.RawPath)
	assert.Equal(t, "q=1&m=x&m=y", event.RawQuery)
	assert.Equal(t, map[string]string{"q": "1", "m": "x,y"}, event.Query)
	assert.False(t, event.Base64)
	assert.Equal(t, "anonymous", event.RequestContext.AccountID)
	assert.Equal(t, http.MethodGet, event.RequestContext.HTTP.Method)
	assert.Equal(t, "/a/b", event.RequestContext.HTTP.Path)
	assert.Equal(t, strings.Split(strings.TrimPrefix(fnURL, "http://"), ".")[0], event.RequestContext.APIID)
	assert.Equal(t, "http", event.Headers["x-forwarded-proto"])
	assert.Contains(t, event.Headers, "host")
	assert.NotContains(t, event.Headers, "authorization")

	// A body that is not text is base64, which the answer decodes.
	got = c.callURL(http.MethodPost, fnURL, "/", "application/octet-stream", "\x01\x02")
	assert.Equal(t, "\x01\x02", got.body)

	// An HTTP response object sets the status, the headers and the body.
	fake.mu.Lock()
	fake.response = []byte(`{"statusCode": "418", "headers": {"My-Header": "v"}, "body": {"a": 1}}`)
	fake.mu.Unlock()

	got = c.callURL(http.MethodPost, fnURL, "/", "", "x")
	assert.Equal(t, 418, got.status)
	assert.Equal(t, "v", got.header.Get("My-Header"))
	assert.JSONEq(t, `{"a": 1}`, got.body)
	assert.Equal(t, `{"a": 1}`, got.body, "a body that is an object is written as Python's json.dumps")

	fake.mu.Lock()
	fake.response = []byte(`"just text"`)
	fake.mu.Unlock()

	got = c.callURL(http.MethodPost, fnURL, "/", "", "x")
	assert.Equal(t, "just text", got.body)
	assert.Equal(t, "9", got.header.Get("Content-Length"))

	fake.mu.Lock()
	fake.response = []byte(`{"statusCode":200,"headers":{"Content-Type":"text/html"}}` +
		"\x00\x00\x00\x00\x00\x00\x00\x00Hello, world!")
	fake.mu.Unlock()

	got = c.callURL(http.MethodPost, fnURL, "/", "", "x")
	assert.Equal(t, "Hello, world!", got.body, "a streamed response's body follows its metadata")
	assert.Equal(t, "text/html", got.header.Get("Content-Type"))

	fake.mu.Lock()
	fake.response = nil
	fake.mu.Unlock()

	// A function error is a 502.
	got = c.callURL(http.MethodPost, fnURL, "/", "text/plain", "fail")
	assert.Equal(t, http.StatusBadGateway, got.status)
	assert.Equal(t, "Internal Server Error", got.body)

	// An unknown URL is refused as LocalStack refuses it.
	got = c.callURL(http.MethodGet, "http://0123456789abcdefghijklmnopqrstuv.lambda-url.us-east-1.localhost/",
		"/", "", "")
	assert.Equal(t, http.StatusForbidden, got.status)
	assert.Equal(t, `{"Message":null}`, got.body)
	assert.Equal(t, "AccessDeniedException", got.header.Get("X-Amzn-Errortype"))

	// Once deleted, the URL is unknown.
	c.ok(http.StatusNoContent, http.MethodDelete, urlPath+"fn/url", nil)
	got = c.callURL(http.MethodGet, fnURL, "/", "", "")
	assert.Equal(t, http.StatusForbidden, got.status)
}

// TestFunctionURLSharedID: two functions tagged with the same custom id
// share a URL id. A call reaches the URL LocalStack's router keeps, the last
// it walks to: the function created last, whatever order the URLs were
// created in, across a snapshot and restore; the other once that URL goes,
// and none after a reset.
func TestFunctionURLSharedID(t *testing.T) {
	fake := newFakeEngine()
	fake.answerFunction = true
	p, c := newInvoker(t, fake, time.Minute)

	for _, name := range []string{"fn-a", "fn-b"} {
		c.create(name, zipOf(t, "x"), obj{fieldTags: obj{tagCustomURL: "shared"}})
		c.active(name)
	}

	var fnURL string

	for _, name := range []string{"fn-b", "fn-a"} {
		created := c.ok(http.StatusCreated, http.MethodPost, urlPath+name+"/url", obj{fieldAuthType: authNone})
		fnURL, _ = created["FunctionUrl"].(string)
	}

	reached := func(step string) string {
		t.Helper()

		got := c.callURL(http.MethodGet, fnURL, "/", "", "")
		require.Equal(t, http.StatusOK, got.status, step)

		return got.body
	}

	assert.Contains(t, reached("both"), "fn-b", "the function created last wins")

	var snap bytes.Buffer
	require.NoError(t, p.Snapshot(&snap))
	require.NoError(t, p.Restore(&snap))
	assert.Contains(t, reached("restored"), "fn-b", "the order survives a restore")

	c.ok(http.StatusNoContent, http.MethodDelete, urlPath+"fn-b/url", nil)
	assert.Contains(t, reached("one left"), "fn-a", "the other keeps the id")

	p.Reset("", "")
	assert.Equal(t, http.StatusForbidden, c.callURL(http.MethodGet, fnURL, "/", "", "").status, "reset")
}

// TestFunctionURLFollowsTheHost: a URL is answered under the host the
// settings name at the time of the answer, so a URL restored into a provider
// under another host is answered with that host, not the one it was made
// under.
func TestFunctionURLFollowsTheHost(t *testing.T) {
	before, c := newProvider(t, time.Hour)

	c.create("fn", zipOf(t, "return 1"), obj{fieldTags: obj{tagCustomURL: "my-id"}})
	created := c.ok(http.StatusCreated, http.MethodPost, urlPath+"fn/url", obj{fieldAuthType: authNone})
	require.Equal(t, "http://my-id.lambda-url.us-east-1."+c.host+"/", created["FunctionUrl"])

	var snap bytes.Buffer
	require.NoError(t, before.Snapshot(&snap))

	after, moved := newProvider(t, time.Hour)
	require.NotEqual(t, c.host, moved.host, "the second provider is served under another host")
	require.NoError(t, after.Restore(&snap))

	want := "http://my-id.lambda-url.us-east-1." + moved.host + "/"
	assert.Equal(t, want, moved.ok(http.StatusOK, http.MethodGet, urlPath+"fn/url", nil)["FunctionUrl"])

	listed := moved.ok(http.StatusOK, http.MethodGet, urlPath+"fn/urls", nil)
	configs, _ := listed["FunctionUrlConfigs"].([]any)
	require.Len(t, configs, 1)

	first, _ := configs[0].(map[string]any)
	assert.Equal(t, want, first["FunctionUrl"])

	updated := moved.ok(http.StatusOK, http.MethodPut, urlPath+"fn/url", obj{})
	assert.Equal(t, want, updated["FunctionUrl"])
}
