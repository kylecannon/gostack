package main

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/kylecannon/gostack/internal/blob"
	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/dynamodb"
	"github.com/kylecannon/gostack/internal/service/kms"
	"github.com/kylecannon/gostack/internal/service/s3"
	"github.com/kylecannon/gostack/internal/service/secretsmanager"
	"github.com/kylecannon/gostack/internal/service/sns"
	sqsservice "github.com/kylecannon/gostack/internal/service/sqs"
	"github.com/kylecannon/gostack/internal/service/ssm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mixedServer is every service the mixed workload loads behind one gateway, in
// this process, with SNS delivering to SQS through it as it does in the
// container: the workload is checked against the services, not a fake of them.
func mixedServer(t *testing.T) client {
	t.Helper()

	return faultyMixedServer(t, nil)
}

// faultyMixedServer is mixedServer with a fault in front of it: a request fault
// takes is answered with a 400 and never reaches the services.
func faultyMixedServer(t *testing.T, f *fault) client {
	t.Helper()

	topics := sns.New(nil, nil)
	queues := sqsservice.New(func() sqsservice.Settings { return sqsservice.Settings{} }, func(string) {})

	t.Cleanup(queues.Close)

	regs := []service.Registration{
		queues.Registration(),
		s3.New(func() s3.Settings { return s3.Settings{} }, blob.NewEphemeral(t.TempDir())).Registration(),
		dynamodb.New(func() dynamodb.Settings { return dynamodb.Settings{} }, nil).Registration(),
		kms.New(nil).Registration(),
		topics.Registration(),
		secretsmanager.New(nil).Registration(),
		ssm.New().Registration(),
	}

	g, err := gateway.New(
		func() gateway.Settings { return gateway.Settings{Listen: []string{listenAll}} }, regs, topics.MountProtocol, nil,
	)
	require.NoError(t, err)

	topics.Bind(g.Handler())

	for i := range regs {
		if regs[i].Bind != nil {
			regs[i].Bind(g.InternalHandler())
		}
	}

	handler := g.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.takes(t, r) {
			w.Header().Set("Content-Type", "application/x-amz-json-1.0")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"InvalidParameterValue","message":"injected fault"}`))

			return
		}

		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { topics.Close(context.WithoutCancel(t.Context())) })

	return client{endpoint: srv.URL}
}

// Every cell runs every operation with no failed call, and leaves the target
// holding nothing it made: no queue, topic, bucket, table, parameter or secret.
// A soak runs the cell again and again on one container, so anything a run left
// behind would read as the target's own growth.
func Test_mixed_workload_runs_every_operation_and_deletes_what_it_made(t *testing.T) {
	c := mixedServer(t)

	for _, cell := range cellsFor(profileFull, target{}, serviceMixed) {
		t.Run(cell.id(), func(t *testing.T) {
			wl, err := findWorkload(cell.Service, cell.Workload)
			require.NoError(t, err)

			run, err := wl.Run(t.Context(), c, cell, 300*time.Millisecond)
			require.NoError(t, err)
			require.Positive(t, run.Cycles)

			for _, op := range wl.Ops() {
				stats := run.Ops[op]
				assert.Zero(t, stats.Errors, "%s: %s failed", cell.id(), op)
				assert.Positive(t, stats.Count+run.Untimed, "%s ran no %s", cell.id(), op)
			}

			assert.Contains(t, run.Counters, counterEmptyReceives)
			assertNothingLeft(t, c)
		})
	}
}

func assertNothingLeft(t *testing.T, c client) {
	t.Helper()

	ctx := t.Context()
	m := newMixed(c.endpoint, 1)

	queues, err := m.sqs.client.ListQueues(ctx, &sqs.ListQueuesInput{})
	require.NoError(t, err)
	assert.Empty(t, queues.QueueUrls, "queues")

	body, err := m.sns.call(ctx, "ListTopics", "")
	require.NoError(t, err)
	assert.NotContains(t, string(body), "<TopicArn>", "topics")

	buckets, _, err := m.s3.exchange(ctx, http.MethodGet, "/", nil)
	require.NoError(t, err)
	assert.NotContains(t, string(buckets), "<Name>", "buckets")

	var tables struct{ TableNames []string }

	require.NoError(t, m.ddb.call(ctx, "ListTables", map[string]any{}, &tables))
	assert.Empty(t, tables.TableNames, "tables")

	var parameters struct{ Parameters []parameterValue }

	require.NoError(t, m.ssm.call(ctx, "DescribeParameters", map[string]any{}, &parameters))
	assert.Empty(t, parameters.Parameters, "parameters")

	var secrets struct{ SecretList []any }

	require.NoError(t, m.sm.call(ctx, "ListSecrets", map[string]any{}, &secrets))
	assert.Empty(t, secrets.SecretList, "secrets")
}

// fault answers the requests match picks with an error, the next n of them.
type fault struct {
	match func(r *http.Request, action string) bool
	n     atomic.Int64
}

func (f *fault) arm(n int64) { f.n.Store(n) }

// takes reports whether f fails r, and counts it when it does.
func (f *fault) takes(t *testing.T, r *http.Request) bool {
	if f == nil || f.n.Load() <= 0 || !f.match(r, requestAction(t, r)) {
		return false
	}

	return f.n.Add(-1) >= 0
}

// requestAction is the operation of a json or query request, or "" for S3.
func requestAction(t *testing.T, r *http.Request) string {
	if target := r.Header.Get("X-Amz-Target"); target != "" {
		_, action, _ := strings.Cut(target, ".")

		return action
	}

	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		return ""
	}

	// This runs on the server's goroutine, where a test may not stop.
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read the request: %v", err)

		return ""
	}

	r.Body = io.NopCloser(bytes.NewReader(body))

	form, err := url.ParseQuery(string(body))
	if err != nil {
		t.Errorf("parse the form: %v", err)

		return ""
	}

	return form.Get("Action")
}

func actionIs(name string) func(*http.Request, string) bool {
	return func(_ *http.Request, action string) bool { return action == name }
}

// A churn cycle that fails at any step deletes what it made, and a delete the
// target keeps refusing is left to tearDown, which deletes it once the target
// takes it, or fails. A soak counts the memory of what the cell leaves as the
// target's own.
func Test_mixed_churn_deletes_what_a_failed_cycle_made(t *testing.T) {
	deleteObject := func(r *http.Request, _ string) bool {
		return r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/"+churnObject)
	}

	cases := []struct {
		name  string
		match func(*http.Request, string) bool
		// fails is how many requests the fault fails: the measured delete and the
		// untimed one after it, so 2 leaves the bucket to tearDown.
		fails int64
		op    string
		left  int
	}{
		{name: "create", match: actionIs("CreateTable"), fails: 1, op: opMixedChurnCreate},
		{name: "queue ARN", match: actionIs("GetQueueAttributes"), fails: 1, op: opMixedChurnCreate},
		{name: "use", match: actionIs("GetParameter"), fails: 1, op: opMixedChurnUse},
		{name: "first delete", match: deleteObject, fails: 1, op: opMixedChurnDelete},
		{name: "every delete in the cycle", match: deleteObject, fails: 2, op: opMixedChurnDelete, left: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fault{match: tc.match}
			c := faultyMixedServer(t, f)
			m := newMixed(c.endpoint, mixedChurnEvery)
			worker := mixedChurnEvery - 1

			require.NoError(t, m.setUp(t.Context()))

			rec := newRecorder()

			f.arm(tc.fails)
			m.churn(t.Context(), worker, &rec)

			assert.Equal(t, map[string]int{tc.op: 1}, rec.failed)
			assert.Zero(t, rec.cycles)
			assert.Len(t, m.left[worker], tc.left, "what the cycle could not delete")

			require.NoError(t, m.tearDown(t.Context()))
			assertNothingLeft(t, c)
		})
	}

	t.Run("a delete tearDown cannot make fails it", func(t *testing.T) {
		f := &fault{match: deleteObject}
		c := faultyMixedServer(t, f)
		m := newMixed(c.endpoint, mixedChurnEvery)

		require.NoError(t, m.setUp(t.Context()))

		rec := newRecorder()

		f.arm(math.MaxInt64)
		m.churn(t.Context(), mixedChurnEvery-1, &rec)
		require.ErrorContains(t, m.tearDown(t.Context()), "injected fault")
	})
}

// A steady cycle whose receive fails leaves its two messages on the queue. The
// next cycle drains them first, untimed, so it takes its own two and leaves the
// queue empty; without the drain it would take the old two and leave its own.
func Test_mixed_steady_drains_what_a_failed_cycle_left(t *testing.T) {
	f := &fault{match: actionIs("ReceiveMessage")}
	c := faultyMixedServer(t, f)
	m := newMixed(c.endpoint, mixedChurnEvery)

	require.NoError(t, m.setUp(t.Context()))
	t.Cleanup(func() { assert.NoError(t, m.tearDown(context.WithoutCancel(t.Context()))) })

	rec := newRecorder()

	f.arm(1)
	m.steady(t.Context(), 0, &rec)
	assert.Equal(t, map[string]int{opMixedReceive: 1}, rec.failed)
	assert.Equal(t, mixedMessages, m.owed[0])

	m.steady(t.Context(), 0, &rec)
	assert.Equal(t, 1, rec.cycles)
	assert.Zero(t, m.owed[0])

	got, err := m.sqs.receive(t.Context(), m.queues[0], batchSize, 1)
	require.NoError(t, err)
	assert.Empty(t, got, "messages left on the queue")
}

// A churn worker is one in four, so a cell has room for both kinds only from 4
// workers on.
func Test_mixed_workload_refuses_fewer_workers_than_a_churn_group(t *testing.T) {
	_, err := mixedWorkload{}.Run(t.Context(), client{endpoint: "http://127.0.0.1:1"}, mixedCell(3), time.Millisecond)
	require.ErrorIs(t, err, errBadAxis)

	assert.Equal(t, []int{3, 7, 11, 15}, churnWorkers(16))
}

func churnWorkers(n int) []int {
	var out []int

	for i := range n {
		if churns(i) {
			out = append(out, i)
		}
	}

	return out
}

// The full profile runs the mixed cells at 16 and 64, the quick one at 16, and
// the soak profile runs them and nothing else.
func Test_mixed_cells_by_profile(t *testing.T) {
	ids := func(cells []cellSpec) []string {
		out := make([]string, len(cells))
		for i, c := range cells {
			out[i] = c.id()
		}

		return out
	}

	both := []string{"mixed/traffic/persist=off/c=16", "mixed/traffic/persist=off/c=64"}

	assert.Equal(t, both, ids(cellsFor(profileFull, target{persistable: true}, serviceMixed)))
	assert.Equal(t, both[:1], ids(cellsFor(profileQuick, target{}, serviceMixed)))
	assert.Equal(t, both, ids(cellsFor(profileSoak, target{})), "the soak profile lists the mixed cells alone")
	assert.Empty(t, cellsFor(profileLarge, target{}, serviceMixed))
	assert.Equal(t, both[0], mixedWorkload{}.soakCell().id())
}
