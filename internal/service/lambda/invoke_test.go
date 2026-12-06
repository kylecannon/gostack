package lambda_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newInvoker is a Provider whose functions run on fake, served with a
// CloudWatch Logs of its own bound for their output. Idle containers wait
// keepAlive.
func newInvoker(t testing.TB, fake *fakeEngine, keepAlive time.Duration) (*lambda.Provider, *client) {
	t.Helper()

	p, c, _ := newInvokerWithLogs(t, fake, keepAlive)

	return p, c
}

// newInvokerWithLogs is newInvoker that also returns the CloudWatch Logs the
// output goes to.
func newInvokerWithLogs(
	t testing.TB, fake *fakeEngine, keepAlive time.Duration,
) (*lambda.Provider, *client, *logs.Provider) {
	t.Helper()

	return newInvokerTuned(t, fake, keepAlive, nil)
}

// newInvokerTuned is newInvokerWithLogs whose settings tune changes on every
// read; a nil tune changes nothing.
func newInvokerTuned(
	t testing.TB, fake *fakeEngine, keepAlive time.Duration, tune func(*lambda.Settings),
) (*lambda.Provider, *client, *logs.Provider) {
	t.Helper()

	initPath := filepath.Join(t.TempDir(), "init")
	require.NoError(t, os.WriteFile(initPath, []byte("#!/bin/true\n"), 0o600))

	c := &client{t: t}

	var mu sync.Mutex

	p := lambda.New(func() lambda.Settings {
		mu.Lock()
		defer mu.Unlock()

		host, port, _ := net.SplitHostPort(c.host)
		n, _ := strconv.Atoi(port)

		s := lambda.Settings{
			Host: c.host, GatewayPort: n, HostnameFromLambda: host, KeepAlive: keepAlive,
			StartupTimeout: 5 * time.Second, InitPath: initPath,
		}
		if tune != nil {
			tune(&s)
		}

		return s
	}, func(string) {})
	lambda.SetTransitionDelay(p, time.Hour)
	lambda.SetConnect(p, func(context.Context) (lambda.Engine, error) { return fake, nil })
	t.Cleanup(func() { p.Close(context.Background()) })

	reg := p.Registration()
	settings := func() gateway.Settings { return gateway.Settings{Listen: []string{listenAddr}} }

	lp := logs.New()

	g, err := gateway.New(settings, []service.Registration{reg, lp.Registration()}, nil, nil)
	require.NoError(t, err)

	reg.Bind(g.Handler())

	server := httptest.NewServer(g.Handler())
	t.Cleanup(server.Close)

	u, err := url.Parse(server.URL)
	require.NoError(t, err)

	mu.Lock()
	c.p, c.url, c.host = p, server.URL, u.Host
	mu.Unlock()

	return p, c, lp
}

// invoked is an Invoke's answer.
type invoked struct {
	status int
	header http.Header
	body   string
}

// invoke calls Invoke on name with payload and the headers given as
// name, value pairs.
func (c *client) invoke(name, payload string, headers ...string) invoked {
	c.t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		c.url+functionsPath+"/"+name+"/invocations", strings.NewReader(payload))
	require.NoError(c.t, err)

	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/lambda/aws4_request, "+
		"SignedHeaders=host, Signature=x")

	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}

	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)

	return invoked{status: resp.StatusCode, header: resp.Header, body: string(body)}
}

// logsCall calls a CloudWatch Logs operation and decodes its answer, an
// error's included.
func (c *client) logsCall(op string, body obj) obj {
	c.t.Helper()

	raw, err := json.Marshal(body)
	require.NoError(c.t, err)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, c.url+"/", bytes.NewReader(raw))
	require.NoError(c.t, err)

	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "Logs_20140328."+op)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/logs/aws4_request, "+
		"SignedHeaders=host, Signature=x")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)

	defer func() { _ = resp.Body.Close() }()

	out := obj{}
	require.NoError(c.t, json.NewDecoder(resp.Body).Decode(&out))

	return out
}

// logLines is every message in the log group of a function, none when the
// group does not exist.
func (c *client) logLines(name string) []string {
	c.t.Helper()

	group := "/aws/lambda/" + name

	var lines []string

	streams, _ := c.logsCall("DescribeLogStreams", obj{"logGroupName": group})["logStreams"].([]any)
	for _, s := range streams {
		stream, _ := s.(obj)["logStreamName"].(string)

		events, _ := c.logsCall("GetLogEvents", obj{"logGroupName": group, "logStreamName": stream})["events"].([]any)
		for _, e := range events {
			msg, _ := e.(obj)["message"].(string)
			lines = append(lines, msg)
		}
	}

	return lines
}

// TestInvoke: a function runs in a container, answers its payload, writes its
// output to /aws/lambda/<name>, and the next invocation reuses the container.
func TestInvoke(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), obj{fieldEnvironment: obj{fieldVariables: obj{"FOO": "bar"}}})
	c.active("fn")

	got := c.invoke("fn", `{"hello":"world"}`)
	require.Equal(t, http.StatusOK, got.status, got.body)
	assert.JSONEq(t, `{"hello":"world"}`, got.body)
	assert.Equal(t, "$LATEST", got.header.Get("X-Amz-Executed-Version"))
	assert.Empty(t, got.header.Get("X-Amz-Function-Error"))

	env := fake.envOf()
	assert.Equal(t, "bar", env["FOO"], "the function's own variables")
	assert.Equal(t, "fn", env["AWS_LAMBDA_FUNCTION_NAME"])
	assert.Equal(t, "/aws/lambda/fn", env["AWS_LAMBDA_LOG_GROUP_NAME"])
	assert.Equal(t, "index.handler", env["_HANDLER"])
	assert.Equal(t, "3", env["AWS_LAMBDA_FUNCTION_TIMEOUT"])
	assert.Equal(t, "128", env["AWS_LAMBDA_FUNCTION_MEMORY_SIZE"])

	second := c.invoke("fn", `{"n":2}`, "X-Amz-Log-Type", "Tail")
	require.Equal(t, http.StatusOK, second.status, second.body)
	assert.JSONEq(t, `{"n":2}`, second.body)
	assert.Equal(t, 1, fake.createdCount(), "the second invocation reuses the container")

	tail, err := base64.StdEncoding.DecodeString(second.header.Get("X-Amz-Log-Result"))
	require.NoError(t, err)
	assert.Contains(t, string(tail), `print {"n":2}`)

	lines := c.logLines("fn")
	assert.Contains(t, lines, `print {"hello":"world"}`+"\n")
	assert.Contains(t, lines, `print {"n":2}`+"\n")
}

// TestInvokeHandlerError: a handler that raises answers 200 with
// X-Amz-Function-Error: Unhandled and the error payload.
func TestInvokeHandlerError(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, time.Hour)

	c.create("bad", zipOf(t, "x"), nil)
	c.active("bad")

	got := c.invoke("bad", `{"fail":true}`)
	require.Equal(t, http.StatusOK, got.status, got.body)
	assert.Equal(t, "Unhandled", got.header.Get("X-Amz-Function-Error"))
	assert.JSONEq(t, `{"errorMessage": "boom", "errorType": "ValueError"}`, got.body)
	assert.Contains(t, c.logLines("bad"), `print {"fail":true}`+"\n")
}

// TestInvokeTypes: DryRun answers 204 without running, Event 202 and runs in
// the background, and an unknown type is refused.
func TestInvokeTypes(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	got := c.invoke("fn", `{}`, "X-Amz-Invocation-Type", "DryRun")
	assert.Equal(t, http.StatusNoContent, got.status, got.body)
	assert.Zero(t, fake.createdCount())

	got = c.invoke("fn", `{"event":1}`, "X-Amz-Invocation-Type", "Event")
	assert.Equal(t, http.StatusAccepted, got.status, got.body)
	require.Eventually(t, func() bool {
		return len(c.logLines("fn")) > 0
	}, 5*time.Second, 10*time.Millisecond, "the event runs")

	c.fail(http.StatusNotFound, http.MethodPost, functionsPath+"/nope/invocations", obj{},
		"ResourceNotFoundException", "Function not found: "+arnPrefix+"nope:$LATEST")
}

// TestInvokeWithoutDocker: with no engine to run in, Invoke answers
// LocalStack's conflict for a function whose runtime failed.
func TestInvokeWithoutDocker(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	c.fail(http.StatusConflict, http.MethodPost, functionsPath+"/fn/invocations", obj{},
		"ResourceConflictException",
		"The operation cannot be performed at this time. The function is currently in the following state: Failed")
}

// TestInvokeRetire: deleting a function removes its idle container, and an
// idle container is removed once its keep-alive ends.
func TestInvokeRetire(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, 50*time.Millisecond)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")
	require.Equal(t, http.StatusOK, c.invoke("fn", `{}`).status)
	require.Eventually(t, func() bool { return fake.live() == 0 }, 5*time.Second, 5*time.Millisecond,
		"the keep-alive ends")

	fake2 := newFakeEngine()
	_, c2 := newInvoker(t, fake2, time.Hour)

	c2.create("fn", zipOf(t, "x"), nil)
	c2.active("fn")
	require.Equal(t, http.StatusOK, c2.invoke("fn", `{}`).status)
	require.Equal(t, 1, fake2.live())
	c2.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/fn", nil)
	require.Eventually(t, func() bool { return fake2.live() == 0 }, 5*time.Second, 5*time.Millisecond,
		"DeleteFunction removes the container")
}

// TestInvokeKeepAliveReuse: a second invocation within LAMBDA_KEEPALIVE_MS
// reuses the container, and the container is gone once the keep-alive after
// it ends. The keep-alive is read when a container is handed back, so the
// first invocation's is an hour, which no load outlasts, and the second's is
// short. Run it with -race -count=20.
func TestInvokeKeepAliveReuse(t *testing.T) {
	var keepAlive atomic.Int64

	keepAlive.Store(int64(time.Hour))

	fake := newFakeEngine()
	_, c, _ := newInvokerTuned(t, fake, 0, func(s *lambda.Settings) {
		s.KeepAlive = time.Duration(keepAlive.Load())
	})

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	got := c.invoke("fn", `{}`)
	require.Equal(t, http.StatusOK, got.status, got.body)
	require.Equal(t, 1, fake.live())

	keepAlive.Store(int64(10 * time.Millisecond))

	got = c.invoke("fn", `{}`)
	require.Equal(t, http.StatusOK, got.status, got.body)

	assert.Equal(t, 1, fake.createdCount(), "the second invocation reuses the container")
	require.Eventually(t, func() bool { return fake.live() == 0 }, 5*time.Second, 5*time.Millisecond,
		"the keep-alive ends")
}

// TestInvokeKeepAliveZero: LAMBDA_KEEPALIVE_MS=0 removes the container right
// after each invocation, so the next one starts another.
func TestInvokeKeepAliveZero(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, 0)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	for range 2 {
		got := c.invoke("fn", `{}`)
		require.Equal(t, http.StatusOK, got.status, got.body)
		require.Eventually(t, func() bool { return fake.live() == 0 }, 5*time.Second, 5*time.Millisecond,
			"the container goes right after its invocation")
	}

	assert.Equal(t, 2, fake.createdCount(), "each invocation starts a container")
}

// TestInvokeFailedRemovalRetriedAtClose: a container whose removal failed
// after its invocation is removed by Close.
func TestInvokeFailedRemovalRetriedAtClose(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, 0)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	fake.mu.Lock()
	fake.failRemoves = 1
	fake.mu.Unlock()

	require.Equal(t, http.StatusOK, c.invoke("fn", `{}`).status)
	lambda.WaitWork(p)
	require.Equal(t, 1, fake.live(), "the failed removal leaves the container")

	p.Close(context.Background())
	assert.Zero(t, fake.live(), "Close removes it")
}

// TestInvokeFailedCreateKeptForClose: a start whose create fails may still
// have made its container, its answer lost, so when its removal fails too the
// name is kept, and Close removes it.
func TestInvokeFailedCreateKeptForClose(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	fake.mu.Lock()
	fake.failCreates, fake.failRemoves = 1, 1
	fake.mu.Unlock()

	assert.NotEqual(t, http.StatusOK, c.invoke("fn", `{}`).status)

	lambda.WaitWork(p)
	require.Equal(t, 1, lambda.Leftover(p))

	p.Close(context.Background())
	assert.Zero(t, lambda.Leftover(p))
}

// TestInvokeRacesDeleteFunction: a cold start whose version is read before
// DeleteFunction of that version and whose environment is made after it,
// when the delete found nothing to retire, removes its container once its
// invocation ends. The version's code is $LATEST's too, so the invocation
// still runs. Run it with -race -count=20.
func TestInvokeRacesDeleteFunction(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)

	entered, proceed := make(chan struct{}), make(chan struct{})

	var once sync.Once

	lambda.SetConnect(p, func(context.Context) (lambda.Engine, error) {
		once.Do(func() { close(entered) })
		<-proceed

		return fake, nil
	})

	c.create("gone", zipOf(t, "x"), nil)
	c.active("gone")
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/gone/versions", nil)
	lambda.SettleAll(p)

	res := make(chan invoked, 1)

	go func() { res <- c.invoke("gone:1", `{"n":1}`) }()

	// The invocation has read the version and waits for the engine.
	<-entered
	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/gone?Qualifier=1", nil)
	close(proceed)

	got := <-res
	require.Equal(t, http.StatusOK, got.status, got.body)
	assert.JSONEq(t, `{"n":1}`, got.body)
	require.Eventually(t, func() bool { return fake.live() == 0 }, 5*time.Second, 5*time.Millisecond,
		"the deleted function's container is removed")
}

// lambdaGoroutines are the goroutines running code of the lambda package
// outside the tests.
func lambdaGoroutines() []string {
	buf := make([]byte, 1<<22)
	buf = buf[:runtime.Stack(buf, true)]

	var found []string

	for g := range strings.SplitSeq(string(buf), "\n\n") {
		if strings.Contains(g, "internal/service/lambda.") && !strings.Contains(g, "lambda_test.") {
			found = append(found, g)
		}
	}

	return found
}

// TestInvokeConcurrentClose: invocations of two functions run at once, each
// answering its own payload, while another function is mid-start when Close
// runs. Close removes every container, the start included, and leaves no
// goroutine of the package. Run it with -race -count=20.
func TestInvokeConcurrentClose(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)

	for _, name := range []string{"a", "b", "slow"} {
		c.create(name, zipOf(t, "x"), nil)
	}

	lambda.SettleAll(p)

	const callers = 8

	var wg sync.WaitGroup

	for i := range callers {
		wg.Go(func() {
			name := []string{"a", "b"}[i%2]
			payload := fmt.Sprintf(`{"i":%d}`, i)

			got := c.invoke(name, payload)
			assert.Equal(t, http.StatusOK, got.status, got.body)
			assert.JSONEq(t, payload, got.body)
		})
	}

	wg.Wait()

	fake.mu.Lock()
	fake.hold = make(chan struct{})
	fake.mu.Unlock()

	for len(fake.started) > 0 {
		<-fake.started
	}

	slow := make(chan invoked, 1)

	go func() { slow <- c.invoke("slow", `{}`) }()

	<-fake.started

	p.Close(context.Background())

	got := <-slow
	assert.NotEqual(t, http.StatusOK, got.status, "an invocation cut by Close does not succeed: %s", got.body)
	assert.Zero(t, fake.live(), "Close removes every container")

	require.Eventually(t, func() bool { return len(lambdaGoroutines()) == 0 }, 5*time.Second, 5*time.Millisecond,
		"goroutines left: %v", lambdaGoroutines())
}
