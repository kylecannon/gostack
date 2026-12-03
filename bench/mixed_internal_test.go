package main

import (
	"context"
	"net/http"
	"net/http/httptest"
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

	srv := httptest.NewServer(g.Handler())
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
