package lambda_test

import (
	"bytes"
	"net/http"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAccount = "000000000000"
	testRegion  = "us-east-1"
)

// TestAllocationKept: the allocation a State keeps for the leases of
// functions with no reservation is what a walk of its functions sums, after
// every call that moves a reservation, a provisioned config or a function,
// and after a restore and a reset.
func TestAllocationKept(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)

	check := func(step string, want int) {
		t.Helper()

		kept, walked := lambda.Allocated(p, testAccount, testRegion)
		assert.Equal(t, walked, kept, step)
		assert.Equal(t, want, kept, step)
	}

	for _, name := range []string{"a", "b"} {
		c.create(name, zipOf(t, name), obj{fieldPublish: true})
		lambda.SettleAll(p)
		c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/"+name+"/aliases",
			obj{fieldName: aliasLive, fieldFunctionVersion: "1"})
	}

	check("no reservation, no config", 0)

	c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("a"), obj{fieldReservedConcurrency: 10})
	check("a reserves 10", 10)

	c.ok(http.StatusAccepted, http.MethodPut, provisionedPathOf("a", "1"), obj{fieldProvisions: 4})
	check("a's provisioned config is inside its reservation", 10)

	c.ok(http.StatusAccepted, http.MethodPut, provisionedPathOf("b", aliasLive), obj{fieldProvisions: 3})
	check("b provisions 3", 13)

	c.ok(http.StatusAccepted, http.MethodPut, provisionedPathOf("b", aliasLive), obj{fieldProvisions: 5})
	check("b's config put again", 15)

	c.ok(http.StatusNoContent, http.MethodDelete, concurrencyPathOf("a"), nil)
	check("a's reservation gone, its config left", 9)

	var snap bytes.Buffer
	require.NoError(t, p.Snapshot(&snap))
	require.NoError(t, p.Restore(&snap))
	check("restored", 9)

	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/b/aliases/"+aliasLive, nil)
	check("b's alias went with its config", 4)

	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/a?Qualifier=1", nil)
	check("a's version went with its config", 0)

	c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("b"), obj{fieldReservedConcurrency: 7})
	check("b reserves 7", 7)

	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/b", nil)
	check("b deleted", 0)

	c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("a"), obj{fieldReservedConcurrency: 2})
	p.Reset(testAccount, testRegion)
	check("reset", 0)

	lambda.WaitWork(p)
}

// TestUnreservedLeases: the leases of functions with no reservation share
// what the reservations leave of the account's 1000, counted as they are
// taken and handed back.
func TestUnreservedLeases(t *testing.T) {
	_, c := newProvider(t, time.Hour)
	p := c.p

	c.create("free", zipOf(t, "x"), nil)
	c.create("other", zipOf(t, "y"), nil)
	c.create("reserved", zipOf(t, "z"), nil)
	c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("reserved"), obj{fieldReservedConcurrency: 900})

	done := make([]func(), 0, 100)

	for i := range 100 {
		name := "free"
		if i%2 == 1 {
			name = "other"
		}

		release, err := lambda.Lease(p, testAccount, testRegion, name, "$LATEST")
		require.NoError(t, err, "lease %d", i)

		done = append(done, release)
	}

	_, err := lambda.Lease(p, testAccount, testRegion, "free", "$LATEST")
	require.Error(t, err, "the 101st lease is over what the reservation leaves")
	assert.Contains(t, err.Error(), "Rate Exceeded")

	release, err := lambda.Lease(p, testAccount, testRegion, "reserved", "$LATEST")
	require.NoError(t, err, "the reserved function has its own")
	release()

	done[0]()

	release, err = lambda.Lease(p, testAccount, testRegion, "other", "$LATEST")
	require.NoError(t, err, "a lease handed back frees one")

	release()

	for _, release := range done[1:] {
		release()
	}

	assert.Zero(t, lambda.Leases(p))
}
