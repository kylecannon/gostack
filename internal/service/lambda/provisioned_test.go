package lambda_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// provisionedReady waits for the config of fn:qualifier to read READY.
func (c *client) provisionedReady(fn, qualifier string) obj {
	c.t.Helper()

	var got obj

	require.Eventually(c.t, func() bool {
		got = c.ok(http.StatusOK, http.MethodGet, provisionedPathOf(fn, qualifier), nil)

		return got["Status"] == statusReady
	}, 5*time.Second, 5*time.Millisecond, "a guard against a hang: %s:%s never turned READY", fn, qualifier)

	return got
}

// TestProvisionedEnvironmentsHaveNoKeepAlive: provisioned environments stay
// with LAMBDA_KEEPALIVE_MS=0, and run every invocation of their version
// without a cold start, as LocalStack arms the keep-alive of on-demand
// environments only; deleting the config removes them.
func TestProvisionedEnvironmentsHaveNoKeepAlive(t *testing.T) {
	fake := newFakeEngine()
	fake.answerInit = true
	p, c := newInvoker(t, fake, 0)

	c.create("fn", zipOf(t, "x"), obj{fieldPublish: true})
	lambda.SettleAll(p)

	c.ok(http.StatusAccepted, http.MethodPut, provisionedPathOf("fn", "1"), obj{fieldProvisions: 2})
	got := c.provisionedReady("fn", "1")
	assert.InDelta(t, 2, got["AllocatedProvisionedConcurrentExecutions"], 0)

	lambda.WaitWork(p)
	require.Equal(t, 2, fake.live(), "both environments wait idle")

	for range 3 {
		assert.JSONEq(t, `"provisioned-concurrency"`, c.invoke("fn:1", `{}`).body)
	}

	lambda.WaitWork(p)
	assert.Equal(t, 2, fake.live())
	assert.Equal(t, 2, fake.createdCount(), "no invocation started a container")

	c.ok(http.StatusNoContent, http.MethodDelete, provisionedPathOf("fn", "1"), nil)
	lambda.WaitWork(p)
	assert.Zero(t, fake.live(), "deleting the config removes its environments")
}

// TestProvisionedDeleteBeforeStart: a config deleted before its environments
// are made leaves none of them behind.
func TestProvisionedDeleteBeforeStart(t *testing.T) {
	fake := newFakeEngine()
	fake.answerInit = true
	p, c := newInvoker(t, fake, time.Hour)

	gate := make(chan struct{})
	lambda.SetConnect(p, func(context.Context) (lambda.Engine, error) {
		<-gate

		return fake, nil
	})

	c.create("fn", zipOf(t, "x"), obj{fieldPublish: true})
	lambda.SettleAll(p)

	c.ok(http.StatusAccepted, http.MethodPut, provisionedPathOf("fn", "1"), obj{fieldProvisions: 2})
	c.ok(http.StatusNoContent, http.MethodDelete, provisionedPathOf("fn", "1"), nil)
	close(gate)

	lambda.WaitWork(p)
	assert.Zero(t, fake.live(), "the environments of a deleted config are removed once started")
}

// TestProvisionedFollowsItsAlias: moving an alias with a config retires the
// old version's environments and provisions the new version's, as
// LocalStack's update_alias does.
func TestProvisionedFollowsItsAlias(t *testing.T) {
	fake := newFakeEngine()
	fake.answerInit = true
	p, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), obj{fieldPublish: true})
	lambda.SettleAll(p)
	c.ok(http.StatusOK, http.MethodPut, functionsPath+"/fn/configuration", obj{fieldTimeout: 5})
	lambda.SettleAll(p)
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/versions", nil)
	lambda.SettleAll(p)
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/aliases",
		obj{fieldName: aliasLive, fieldFunctionVersion: "1"})

	c.ok(http.StatusAccepted, http.MethodPut, provisionedPathOf("fn", aliasLive), obj{fieldProvisions: 1})
	c.provisionedReady("fn", aliasLive)
	lambda.WaitWork(p)
	require.Equal(t, "1", fake.envOf()["AWS_LAMBDA_FUNCTION_VERSION"])

	c.ok(http.StatusOK, http.MethodPut, functionsPath+"/fn/aliases/live", obj{fieldFunctionVersion: "2"})
	got := c.provisionedReady("fn", aliasLive)
	assert.InDelta(t, 1, got["AllocatedProvisionedConcurrentExecutions"], 0)

	lambda.WaitWork(p)
	require.Equal(t, 1, fake.live(), "version 1's environment is gone")
	assert.Equal(t, "2", fake.envOf()["AWS_LAMBDA_FUNCTION_VERSION"])
	assert.JSONEq(t, `"provisioned-concurrency"`, c.invoke("fn:2", `{}`).body)
	assert.JSONEq(t, `"on-demand"`, c.invoke("fn:1", `{}`).body)
}

// TestProvisionedAliasOfDeletedVersion: a config put on an alias whose
// version was deleted is refused, never stored IN_PROGRESS for good.
func TestProvisionedAliasOfDeletedVersion(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), obj{fieldPublish: true})
	lambda.SettleAll(p)
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/aliases",
		obj{fieldName: aliasLive, fieldFunctionVersion: "1"})
	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/fn?Qualifier=1", nil)

	c.fail(http.StatusNotFound, http.MethodPut, provisionedPathOf("fn", aliasLive), obj{fieldProvisions: 1},
		"ResourceNotFoundException", "Function not found: arn:aws:lambda:us-east-1:000000000000:function:fn:1")

	listed := c.ok(http.StatusOK, http.MethodGet, "/2019-09-30/functions/fn/provisioned-concurrency?List=ALL", nil)
	assert.Equal(t, []any{}, listed["ProvisionedConcurrencyConfigs"])

	settings := c.ok(http.StatusOK, http.MethodGet, "/2016-08-19/account-settings", nil)
	assert.InDelta(t, 1000, member(t, settings, "AccountLimit")["UnreservedConcurrentExecutions"], 0)
}
