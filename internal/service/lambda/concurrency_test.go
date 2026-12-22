package lambda_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	throttledReason = "ReservedFunctionConcurrentInvocationLimitExceeded"
	statusReady     = "READY"
	fieldProvisions = "ProvisionedConcurrentExecutions"
)

// concurrencyPathOf is the PutFunctionConcurrency path of name.
func concurrencyPathOf(name string) string {
	return "/2017-10-31/functions/" + name + "/concurrency"
}

// provisionedPathOf is the provisioned concurrency path of name's qualifier.
func provisionedPathOf(name, qualifier string) string {
	return "/2019-09-30/functions/" + name + "/provisioned-concurrency?Qualifier=" + qualifier
}

// blocking makes fake hold the result of every invocation whose payload
// holds "block" until the returned function is called.
func blocking(fake *fakeEngine) func() {
	blocked := make(chan struct{})

	fake.mu.Lock()
	fake.blocked = blocked
	fake.mu.Unlock()

	var once sync.Once

	return func() { once.Do(func() { close(blocked) }) }
}

// invocations is how many invocations reached a container of fake.
func invocations(fake *fakeEngine) int {
	fake.mu.Lock()
	defer fake.mu.Unlock()

	n := 0
	for _, c := range fake.containers {
		n += len(c.traces)
	}

	return n
}

// assertThrottled checks a 429 as LocalStack's CountingService raises it.
func assertThrottled(t *testing.T, got invoked) {
	t.Helper()

	require.Equal(t, http.StatusTooManyRequests, got.status, got.body)
	assert.Equal(t, "TooManyRequestsException", got.header.Get("X-Amzn-Errortype"))
	assert.JSONEq(t, `{"__type":"TooManyRequestsException","Type":"User","Reason":"`+throttledReason+`",`+
		`"message":"Rate Exceeded."}`, got.body)
}

// TestReservedConcurrencyThrottles: a function that reserved one execution
// answers 429 to a synchronous invocation while another runs, and runs the
// next once that one ends; a reservation of 0 throttles every one. No lease
// is left once the invocations end.
func TestReservedConcurrencyThrottles(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)
	release := blocking(fake)

	t.Cleanup(release)

	c.create("fn", zipOf(t, "x"), nil)
	lambda.SettleAll(p)

	c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("fn"), obj{fieldReservedConcurrency: 1})

	first := make(chan invoked, 1)

	go func() { first <- c.invoke("fn", `{"block": 1}`) }()

	require.Eventually(t, func() bool { return invocations(fake) == 1 }, 5*time.Second, 5*time.Millisecond,
		"a guard against a hang: the first invocation never started")

	assertThrottled(t, c.invoke("fn", `{}`))

	release()

	got := <-first
	assert.Equal(t, http.StatusOK, got.status, got.body)

	got = c.invoke("fn", `{"n": 2}`)
	assert.Equal(t, http.StatusOK, got.status, got.body)

	c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("fn"), obj{fieldReservedConcurrency: 0})
	assertThrottled(t, c.invoke("fn", `{}`))

	assert.Zero(t, lambda.Leases(p), "every lease is handed back")
}

// TestReservedConcurrencyHoldsEvents: an Event invocation that finds the
// reservation full is not run and waits for a retry, which runs it once the
// reservation has room.
func TestReservedConcurrencyHoldsEvents(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)
	release := blocking(fake)

	t.Cleanup(release)

	c.create("fn", zipOf(t, "x"), nil)
	lambda.SettleAll(p)

	c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("fn"), obj{fieldReservedConcurrency: 1})

	first := make(chan invoked, 1)

	go func() { first <- c.invoke("fn", `{"block": 1}`) }()

	require.Eventually(t, func() bool { return invocations(fake) == 1 }, 5*time.Second, 5*time.Millisecond,
		"a guard against a hang: the first invocation never started")

	got := c.invoke("fn", `{"event": 1}`, "X-Amz-Invocation-Type", "Event")
	require.Equal(t, http.StatusAccepted, got.status, got.body)

	require.Eventually(t, func() bool { return lambda.PendingRetries(p) == 1 }, 5*time.Second, 5*time.Millisecond,
		"a guard against a hang: the throttled event never armed its retry")
	assert.Equal(t, 1, invocations(fake), "the throttled event did not run")

	release()
	<-first

	lambda.FireRetries(p)
	lambda.WaitWork(p)

	assert.Equal(t, 2, invocations(fake), "the retry ran the event")
	assert.Zero(t, lambda.Leases(p), "every lease is handed back")
}

// TestThrottledEventRetriesEachSecond: a throttled Event invocation is tried
// again every second, however often it was throttled, as LocalStack's event
// manager retries it, so it runs within a second of the reservation freeing.
func TestThrottledEventRetriesEachSecond(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)
	release := blocking(fake)

	t.Cleanup(release)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")
	c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("fn"), obj{fieldReservedConcurrency: 1})

	first := make(chan invoked, 1)

	go func() { first <- c.invoke("fn", `{"block": 1}`) }()

	require.Eventually(t, func() bool { return invocations(fake) == 1 }, 5*time.Second, 5*time.Millisecond,
		"a guard against a hang: the first invocation never started")

	got := c.invoke("fn", `{"event": 1}`, "X-Amz-Invocation-Type", "Event")
	require.Equal(t, http.StatusAccepted, got.status, got.body)

	// Each throttled try is retried after 1 s; doubling waits would arm 2 s,
	// then 4 s.
	for try := range 4 {
		require.Eventually(t, func() bool { return lambda.PendingRetries(p) == 1 }, 5*time.Second,
			time.Millisecond, "a guard against a hang: throttled try %d never armed its retry", try)
		assert.Equal(t, []time.Duration{time.Second}, lambda.RetryDelays(p), "try %d", try)
		lambda.FireRetries(p)
	}

	require.Eventually(t, func() bool { return lambda.PendingRetries(p) == 1 }, 5*time.Second, time.Millisecond,
		"a guard against a hang: the last throttled try never armed its retry")
	release()
	<-first

	lambda.FireRetries(p)
	lambda.WaitWork(p)
	assert.Equal(t, 2, invocations(fake), "the retry ran the event once the reservation freed")
}

// TestEventsLeaseInQueueOrder: an Event invocation takes its lease before it
// answers 202, so of two queued against a reservation of 1 the first runs
// and the second waits for a retry, however late the first one's try
// starts.
func TestEventsLeaseInQueueOrder(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)
	release := blocking(fake)

	t.Cleanup(release)

	start := lambda.HoldTries(p)
	t.Cleanup(start)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")
	c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("fn"), obj{fieldReservedConcurrency: 1})

	for _, payload := range []string{`{"block": 1}`, `{"second": 1}`} {
		got := c.invoke("fn", payload, "X-Amz-Invocation-Type", "Event")
		require.Equal(t, http.StatusAccepted, got.status, got.body)
	}

	assert.Equal(t, 1, lambda.Leases(p), "the first event holds the lease before either try starts")

	start()

	require.Eventually(t, func() bool { return invocations(fake) == 1 && lambda.PendingRetries(p) == 1 },
		5*time.Second, time.Millisecond, "a guard against a hang: the first event never ran or the second never waited")
	assert.Zero(t, fake.finished.Load(), "the event running is the first, which blocks")

	release()
	require.Eventually(t, func() bool { return lambda.Leases(p) == 0 }, 5*time.Second, time.Millisecond,
		"a guard against a hang: the first event never handed its lease back")
	lambda.FireRetries(p)
	lambda.WaitWork(p)
	assert.Equal(t, 2, invocations(fake), "the retry ran the second event once the first freed the lease")
}

// TestQueuedLeaseReturned: the lease an Event takes when it is queued is
// handed back when its try never runs: the function is gone, its
// reservation fell to 0, or the provider is closing.
func TestQueuedLeaseReturned(t *testing.T) {
	queued := func(t *testing.T) (*lambda.Provider, *client, func()) {
		t.Helper()

		fake := newFakeEngine()
		p, c := newInvoker(t, fake, time.Hour)
		start := lambda.HoldTries(p)

		t.Cleanup(start)

		c.create("fn", zipOf(t, "x"), nil)
		c.active("fn")
		c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("fn"), obj{fieldReservedConcurrency: 1})

		got := c.invoke("fn", `{}`, "X-Amz-Invocation-Type", "Event")
		require.Equal(t, http.StatusAccepted, got.status, got.body)
		require.Equal(t, 1, lambda.Leases(p))

		return p, c, start
	}

	t.Run("function deleted", func(t *testing.T) {
		p, c, start := queued(t)

		c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/fn", nil)
		start()
		lambda.WaitWork(p)
		assert.Zero(t, lambda.Leases(p))
	})

	t.Run("reservation 0", func(t *testing.T) {
		p, c, start := queued(t)

		c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("fn"), obj{fieldReservedConcurrency: 0})
		start()
		lambda.WaitWork(p)
		assert.Zero(t, lambda.Leases(p))
	})

	t.Run("closing", func(t *testing.T) {
		fake := newFakeEngine()
		p, c := newInvoker(t, fake, time.Hour)

		c.create("fn", zipOf(t, "x"), nil)
		c.active("fn")
		c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("fn"), obj{fieldReservedConcurrency: 1})
		p.Close(t.Context())

		got := c.invoke("fn", `{}`, "X-Amz-Invocation-Type", "Event")
		assert.NotEqual(t, http.StatusAccepted, got.status, got.body)
		assert.Zero(t, lambda.Leases(p))
	})
}

// TestEngineFailureReturnsTheLease: a try that cannot reach the container
// engine, which the Invoke that queued it found, hands back the lease its
// event took when it was queued, so the event's retry, and every other
// invocation, still finds the reservation free.
func TestEngineFailureReturnsTheLease(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)
	start := lambda.HoldTries(p)

	t.Cleanup(start)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")
	c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("fn"), obj{fieldReservedConcurrency: 1})

	got := c.invoke("fn", `{}`, "X-Amz-Invocation-Type", "Event")
	require.Equal(t, http.StatusAccepted, got.status, got.body)
	require.Equal(t, 1, lambda.Leases(p), "the queued event holds its lease")

	lambda.LoseEngine(p)
	start()
	lambda.WaitWork(p)
	assert.Zero(t, lambda.Leases(p), "the try that found no engine handed its lease back")
	assert.Equal(t, []time.Duration{time.Second}, lambda.RetryDelays(p),
		"the event waits 1 s for a retry, as a failure of Lambda itself does, not as a throttled one")
}

// TestProvisionedConcurrency: a config on a version answers IN_PROGRESS,
// starts its environments with AWS_LAMBDA_INITIALIZATION_TYPE
// provisioned-concurrency and turns READY; the version then runs on them,
// $LATEST runs on-demand, and an invocation beyond the provisioned ones runs
// on-demand too. The reservation cannot fall below what is provisioned, and
// $LATEST is throttled when the two are equal.
func TestProvisionedConcurrency(t *testing.T) {
	fake := newFakeEngine()
	fake.answerInit = true
	p, c := newInvoker(t, fake, time.Hour)
	release := blocking(fake)

	t.Cleanup(release)

	c.create("fn", zipOf(t, "x"), nil)
	lambda.SettleAll(p)
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/versions", nil)
	lambda.SettleAll(p)

	put := c.ok(http.StatusAccepted, http.MethodPut, provisionedPathOf("fn", "1"), obj{fieldProvisions: 1})
	assert.Equal(t, "IN_PROGRESS", put["Status"])
	assert.InDelta(t, 0, put["AllocatedProvisionedConcurrentExecutions"], 0)

	require.Eventually(t, func() bool {
		return c.ok(http.StatusOK, http.MethodGet, provisionedPathOf("fn", "1"), nil)["Status"] == statusReady
	}, 5*time.Second, 5*time.Millisecond, "a guard against a hang: the config never turned READY")

	got := c.ok(http.StatusOK, http.MethodGet, provisionedPathOf("fn", "1"), nil)
	assert.InDelta(t, 1, got["AllocatedProvisionedConcurrentExecutions"], 0)
	assert.InDelta(t, 1, got["AvailableProvisionedConcurrentExecutions"], 0)

	assert.JSONEq(t, `"provisioned-concurrency"`, c.invoke("fn:1", `{}`).body)
	assert.JSONEq(t, `"on-demand"`, c.invoke("fn", `{}`).body)

	busy := make(chan invoked, 1)

	go func() { busy <- c.invoke("fn:1", `{"block": 1}`) }()

	require.Eventually(t, func() bool { return lambda.Leases(p) == 1 && invocations(fake) == 3 },
		5*time.Second, 5*time.Millisecond, "a guard against a hang: the blocking invocation never started")

	more := make(chan invoked, 1)

	go func() { more <- c.invoke("fn:1", `{}`) }()

	assert.JSONEq(t, `"on-demand"`, (<-more).body, "with the provisioned one busy the version runs on-demand")

	release()
	assert.JSONEq(t, `"provisioned-concurrency"`, (<-busy).body)

	c.fail(http.StatusBadRequest, http.MethodPut, concurrencyPathOf("fn"), obj{fieldReservedConcurrency: 0},
		"InvalidParameterValueException",
		" ReservedConcurrentExecutions  0 should not be lower than function's total provisioned concurrency [1].")

	c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("fn"), obj{fieldReservedConcurrency: 1})
	assertThrottled(t, c.invoke("fn", `{}`))
	assert.JSONEq(t, `"provisioned-concurrency"`, c.invoke("fn:1", `{}`).body)

	settings := c.ok(http.StatusOK, http.MethodGet, "/2016-08-19/account-settings", nil)
	assert.InDelta(t, 998, member(t, settings, "AccountLimit")["UnreservedConcurrentExecutions"], 0,
		"the reservation and the provisioned config both come off")

	c.ok(http.StatusNoContent, http.MethodDelete, provisionedPathOf("fn", "1"), nil)
	c.fail(http.StatusNotFound, http.MethodGet, provisionedPathOf("fn", "1"), nil,
		"ProvisionedConcurrencyConfigNotFoundException", "No Provisioned Concurrency Config found for this function")
	assert.JSONEq(t, `"on-demand"`, c.invoke("fn:1", `{}`).body)

	assert.Zero(t, lambda.Leases(p), "every lease is handed back")
}

// TestProvisionedConcurrencyInitFailure: a config whose environments fail to
// start turns FAILED with FUNCTION_ERROR_INIT_FAILURE and none allocated, and
// the version runs on-demand.
func TestProvisionedConcurrencyInitFailure(t *testing.T) {
	fake := newFakeEngine()
	fake.answerInit = true
	fake.failProvisioned = true
	p, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), obj{fieldPublish: true})
	lambda.SettleAll(p)

	c.ok(http.StatusAccepted, http.MethodPut, provisionedPathOf("fn", "1"), obj{fieldProvisions: 2})

	require.Eventually(t, func() bool {
		return c.ok(http.StatusOK, http.MethodGet, provisionedPathOf("fn", "1"), nil)["Status"] == "FAILED"
	}, 5*time.Second, 5*time.Millisecond, "a guard against a hang: the config never turned FAILED")

	got := c.ok(http.StatusOK, http.MethodGet, provisionedPathOf("fn", "1"), nil)
	assert.Equal(t, "FUNCTION_ERROR_INIT_FAILURE", got["StatusReason"])
	assert.InDelta(t, 0, got["AllocatedProvisionedConcurrentExecutions"], 0)

	assert.JSONEq(t, `"on-demand"`, c.invoke("fn:1", `{}`).body)
}

// TestProvisionedConcurrencyErrors: the answers of LocalStack's
// test_provisioned_concurrency_exceptions and test_lambda_provisioned_lifecycle.
func TestProvisionedConcurrencyErrors(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)
	lambda.SettleAll(p)
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/versions", nil)
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/aliases",
		obj{fieldName: "live", fieldFunctionVersion: "1"})
	lambda.SettleAll(p)

	prefix := "arn:aws:lambda:us-east-1:000000000000:function:"

	c.fail(http.StatusNotFound, http.MethodGet, provisionedPathOf("fn", "1"), nil,
		"ProvisionedConcurrencyConfigNotFoundException", "No Provisioned Concurrency Config found for this function")
	c.fail(http.StatusNotFound, http.MethodGet, provisionedPathOf("nofn", "noalias"), nil,
		"ResourceNotFoundException", "Cannot find alias arn: "+prefix+"nofn:noalias")
	c.fail(http.StatusNotFound, http.MethodGet, provisionedPathOf("fn", "10"), nil,
		"ResourceNotFoundException", "Function not found: "+prefix+"fn:10")
	c.fail(http.StatusBadRequest, http.MethodGet, provisionedPathOf("fn", "$LATEST"), nil,
		"InvalidParameterValueException", "The function resource provided must be an alias or a published version.")
	c.fail(http.StatusNotFound, http.MethodGet, "/2019-09-30/functions/nofn/provisioned-concurrency?List=ALL", nil,
		"ResourceNotFoundException", "Function not found: "+prefix+"nofn")
	c.ok(http.StatusNoContent, http.MethodDelete, provisionedPathOf("fn", "1"), nil)
	c.fail(http.StatusBadRequest, http.MethodPut, provisionedPathOf("fn", "1"), obj{fieldProvisions: 0},
		"ValidationException", "1 validation error detected: Value '0' at 'provisionedConcurrentExecutions' failed "+
			"to satisfy constraint: Member must have value greater than or equal to 1")
	c.fail(http.StatusBadRequest, http.MethodPut, provisionedPathOf("fn", "$LATEST"), obj{fieldProvisions: 1},
		"InvalidParameterValueException", "Provisioned Concurrency Configs cannot be applied to unpublished "+
			"function versions.")

	c.ok(http.StatusAccepted, http.MethodPut, provisionedPathOf("fn", "1"), obj{fieldProvisions: 1})
	c.fail(http.StatusConflict, http.MethodPut, provisionedPathOf("fn", "live"), obj{fieldProvisions: 1},
		"ResourceConflictException", "Alias can't be used for Provisioned Concurrency configuration on an "+
			"already Provisioned version")
	c.ok(http.StatusNoContent, http.MethodDelete, provisionedPathOf("fn", "1"), nil)

	c.ok(http.StatusAccepted, http.MethodPut, provisionedPathOf("fn", "live"), obj{fieldProvisions: 1})
	c.fail(http.StatusConflict, http.MethodPut, provisionedPathOf("fn", "1"), obj{fieldProvisions: 1},
		"ResourceConflictException", "Version is pointed by a Provisioned Concurrency alias")

	listed := c.ok(http.StatusOK, http.MethodGet, "/2019-09-30/functions/fn/provisioned-concurrency?List=ALL", nil)
	configs, _ := listed["ProvisionedConcurrencyConfigs"].([]any)
	require.Len(t, configs, 1)
	only, _ := configs[0].(obj)
	assert.Equal(t, prefix+"fn:live", only["FunctionArn"])

	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/fn/aliases/live", nil)
	c.fail(http.StatusNotFound, http.MethodGet, provisionedPathOf("fn", "live"), nil,
		"ResourceNotFoundException", "Cannot find alias arn: "+prefix+"fn:live")

	listed = c.ok(http.StatusOK, http.MethodGet, "/2019-09-30/functions/fn/provisioned-concurrency?List=ALL", nil)
	assert.Equal(t, []any{}, listed["ProvisionedConcurrencyConfigs"], "the alias's config went with it")

	c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("fn"), obj{fieldReservedConcurrency: 2})
	c.ok(http.StatusAccepted, http.MethodPut, provisionedPathOf("fn", "1"), obj{fieldProvisions: 2})
	c.fail(http.StatusBadRequest, http.MethodPut, provisionedPathOf("fn", "1"), obj{fieldProvisions: 3},
		"InvalidParameterValueException", "Requested Provisioned Concurrency should not be greater than the "+
			"reservedConcurrentExecution for function")

	lambda.WaitWork(p)
}

// TestLeasesConcurrent: invocations of a function with a reservation run at
// once from many callers; each answers 200 or 429, never more run at once
// than the reservation, and no lease outlives them. Run it with -race
// -count=20.
func TestLeasesConcurrent(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)
	lambda.SettleAll(p)
	c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("fn"), obj{fieldReservedConcurrency: 2})

	const callers = 12

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		statuses = map[int]int{}
	)

	for range callers {
		wg.Go(func() {
			got := c.invoke("fn", `{}`)
			assert.Contains(t, []int{http.StatusOK, http.StatusTooManyRequests}, got.status, got.body)
			assert.LessOrEqual(t, lambda.Leases(p), 2)

			mu.Lock()
			statuses[got.status]++
			mu.Unlock()
		})
	}

	wg.Wait()

	assert.Positive(t, statuses[http.StatusOK])
	assert.Zero(t, lambda.Leases(p), "every lease is handed back")

	p.Close(context.Background())
	require.Eventually(t, func() bool { return len(lambdaGoroutines()) == 0 }, 5*time.Second, 5*time.Millisecond,
		"a guard against a hang: goroutines left: %v", lambdaGoroutines())
}

// TestProvisioningClose: Close while a config's environments are starting
// ends the starts, removes their containers and leaves no goroutine of the
// package. Run it with -race -count=20.
func TestProvisioningClose(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), obj{fieldPublish: true})
	lambda.SettleAll(p)

	fake.mu.Lock()
	fake.hold = make(chan struct{})
	fake.mu.Unlock()

	c.ok(http.StatusAccepted, http.MethodPut, provisionedPathOf("fn", "1"), obj{fieldProvisions: 2})

	<-fake.started
	<-fake.started

	assert.Equal(t, "IN_PROGRESS", c.ok(http.StatusOK, http.MethodGet, provisionedPathOf("fn", "1"), nil)["Status"])

	p.Close(context.Background())

	assert.Zero(t, fake.live(), "Close removes every container")
	require.Eventually(t, func() bool { return len(lambdaGoroutines()) == 0 }, 5*time.Second, 5*time.Millisecond,
		"a guard against a hang: goroutines left: %v", lambdaGoroutines())
}
