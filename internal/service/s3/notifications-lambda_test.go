package s3_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/blob"
	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/request"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/kylecannon/gostack/internal/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const lambdaFunctionARN = "arn:aws:lambda:us-east-1:" + notifyAcct + ":function:"

func lambdaConfig(arn string) string {
	return `<NotificationConfiguration><CloudFunctionConfiguration><Id>cfg-1</Id><CloudFunction>` + arn +
		`</CloudFunction>` + createdEvents + `</CloudFunctionConfiguration></NotificationConfiguration>`
}

// newLambdaStack runs S3 and Lambda in one gateway that S3 calls through.
func newLambdaStack(t *testing.T) *notifyStack {
	t.Helper()

	return newLambdaStackWith(t, nil)
}

// newLambdaStackWith is newLambdaStack with Lambda's calls answered by serve
// when it is set.
func newLambdaStackWith(t *testing.T, serve func(http.ResponseWriter, *request.Context)) *notifyStack {
	t.Helper()

	provider := s3.New(func() s3.Settings { return s3.Settings{LocalstackHost: localstackHost} },
		blob.NewEphemeral(t.TempDir()))
	functions := lambda.New(func() lambda.Settings { return lambda.Settings{} }, func(string) {})

	t.Cleanup(func() { provider.Close(context.WithoutCancel(t.Context())) })
	t.Cleanup(func() { functions.Close(context.WithoutCancel(t.Context())) })

	lambdaReg := functions.Registration()
	if serve != nil {
		lambdaReg.Serve = serve
	}

	gw, err := gateway.New(
		func() gateway.Settings { return gateway.Settings{Listen: []string{benchListen}} },
		[]service.Registration{provider.Registration(), lambdaReg}, nil, nil,
	)
	require.NoError(t, err)

	provider.Bind(gw.Handler())

	srv := httptest.NewServer(gw.Handler())
	t.Cleanup(srv.Close)

	return &notifyStack{t: t, url: srv.URL, s3: provider}
}

// createFunction creates a Lambda function named name.
func (n *notifyStack) createFunction(name string) {
	n.t.Helper()

	var code bytes.Buffer

	w := zip.NewWriter(&code)
	f, err := w.Create("index.py")
	require.NoError(n.t, err)
	_, err = f.Write([]byte("def handler(e, c):\n    return 1\n"))
	require.NoError(n.t, err)
	require.NoError(n.t, w.Close())

	body, err := json.Marshal(map[string]any{
		"FunctionName": name, "Runtime": "python3.12", "Handler": "index.handler",
		"Role": "arn:aws:iam::" + notifyAcct + ":role/r", "Code": map[string]any{"ZipFile": code.Bytes()},
	})
	require.NoError(n.t, err)

	req, err := http.NewRequestWithContext(n.t.Context(), http.MethodPost, n.url+"/2015-03-31/functions",
		strings.NewReader(string(body)))
	require.NoError(n.t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20250101/us-east-1/lambda/aws4_request, "+
		"SignedHeaders=host, Signature=0")

	resp, err := testClient.Do(req)
	require.NoError(n.t, err)
	require.NoError(n.t, resp.Body.Close())
	require.Equal(n.t, http.StatusCreated, resp.StatusCode)
}

// TestNotificationConfigurationChecksTheFunction: a Lambda target is checked
// for existence with GetFunction, as LocalStack's LambdaNotifier does, unless
// the request skips destination validation.
func TestNotificationConfigurationChecksTheFunction(t *testing.T) {
	n := newLambdaStack(t)

	created := n.s3Call(http.MethodPut, notifyBucket, "", nil)
	require.Equal(t, http.StatusOK, created.status, string(created.body))

	missing := lambdaFunctionARN + "my-lambda"
	got := n.putConfig(lambdaConfig(missing))
	require.Equal(t, http.StatusBadRequest, got.status, string(got.body))
	assert.Contains(t, string(got.body), "<Code>InvalidArgument</Code>")
	assert.Contains(t, string(got.body), "<Message>Unable to validate the following destination configurations</Message>")
	assert.Contains(t, string(got.body), "<ArgumentName>"+missing+"</ArgumentName>")
	assert.Contains(t, string(got.body), "<ArgumentValue>The destination Lambda does not exist</ArgumentValue>")

	skipped := n.s3Call(http.MethodPut, notificationQuery, lambdaConfig(missing), skipDestinationCheck)
	require.Equal(t, http.StatusOK, skipped.status, string(skipped.body))

	n.createFunction("present")

	present := n.putConfig(lambdaConfig(lambdaFunctionARN + "present"))
	require.Equal(t, http.StatusOK, present.status, string(present.body))
}

// TestNotificationConfigurationReportsAFailedFunctionCheck: a Lambda that
// answers 5xx to the existence check is a check that could not be made, an
// InternalError, and not a function that does not exist.
func TestNotificationConfigurationReportsAFailedFunctionCheck(t *testing.T) {
	n := newLambdaStackWith(t, func(w http.ResponseWriter, _ *request.Context) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"__type":"ServiceException","message":"boom"}`))
	})

	created := n.s3Call(http.MethodPut, notifyBucket, "", nil)
	require.Equal(t, http.StatusOK, created.status, string(created.body))

	got := n.putConfig(lambdaConfig(lambdaFunctionARN + "my-lambda"))
	require.Equal(t, http.StatusInternalServerError, got.status, string(got.body))
	assert.Contains(t, string(got.body), "<Code>InternalError</Code>")
	assert.NotContains(t, string(got.body), "does not exist")
}

// invocation is a call Lambda received.
type invocation struct {
	path, invocationType string
	body                 []byte
}

// TestObjectCreatedInvokesTheFunction: a put on a bucket that notifies a
// function invokes it asynchronously with the event's record, as LocalStack's
// LambdaNotifier does.
func TestObjectCreatedInvokesTheFunction(t *testing.T) {
	invoked := make(chan invocation, 1)

	n := newLambdaStackWith(t, func(w http.ResponseWriter, rc *request.Context) {
		if rc.Request.Method != http.MethodPost {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))

			return
		}

		body, _ := io.ReadAll(rc.Request.Body)
		invoked <- invocation{
			path: rc.Request.URL.Path, invocationType: rc.Request.Header.Get("X-Amz-Invocation-Type"), body: body,
		}

		w.WriteHeader(http.StatusAccepted)
	})

	created := n.s3Call(http.MethodPut, notifyBucket, "", nil)
	require.Equal(t, http.StatusOK, created.status, string(created.body))

	arn := lambdaFunctionARN + "on-put"
	got := n.putConfig(lambdaConfig(arn))
	require.Equal(t, http.StatusOK, got.status, string(got.body))

	put := n.s3Call(http.MethodPut, notifyBucket+"/key.txt", "hello", nil)
	require.Equal(t, http.StatusOK, put.status, string(put.body))

	var call invocation

	select {
	case call = <-invoked:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the function was not invoked")
	}

	assert.Equal(t, "/2015-03-31/functions/"+arn+"/invocations", call.path)
	assert.Equal(t, "Event", call.invocationType)

	var payload map[string]any

	require.NoError(t, json.Unmarshal(call.body, &payload), string(call.body))

	records, _ := payload["Records"].([]any)
	require.Len(t, records, 1)

	record, _ := records[0].(map[string]any)
	s3Part, _ := record["s3"].(map[string]any)
	object, _ := s3Part["object"].(map[string]any)

	assert.Equal(t, "ObjectCreated:Put", record["eventName"])
	assert.Equal(t, "cfg-1", s3Part["configurationId"])
	assert.Equal(t, "key.txt", object["key"])
}
