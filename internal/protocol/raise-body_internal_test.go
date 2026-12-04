package protocol

import (
	"bytes"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	raiseMax   = 1 << 20
	raiseLimit = 4 << 20
)

// withRaised sets MaxBody to raiseMax and the raised cap to raiseLimit, and
// the bound as start-up does, after both; it puts the defaults back.
func withRaised(t *testing.T, wait time.Duration) {
	t.Helper()

	SetMaxBody(raiseMax)
	SetRaisedBody(raiseLimit)
	withBound(t, 1, wait)
	t.Cleanup(func() {
		SetRaisedBody(0)
		SetMaxBody(DefaultMaxBody)
	})
}

// raisedRequest is a request whose metered body is size bytes and states
// length (-1: none), its cap raised to limit when limit is not zero.
func raisedRequest(t *testing.T, size int, length, limit int64) (*http.Request, *BodyMeter) {
	t.Helper()

	m, ctx := streamBody(t, size, length)
	if limit != 0 {
		RaiseBody(ctx, limit)
	}

	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "/", http.NoBody)
	require.NoError(t, err)

	r.Body, r.ContentLength = m, length

	return r, m
}

// Test_SetInFlight_FitsTheRaisedBody: the bound is raised to two bodies at the
// raised cap, as it is to two at MaxBody, and with no MaxBody nothing is
// raised.
func Test_SetInFlight_FitsTheRaisedBody(t *testing.T) {
	withRaised(t, time.Second)

	bound, _ := InFlight()
	assert.Equal(t, int64(2*(raiseLimit+1)), bound)

	SetRaisedBody(0)
	SetInFlight(1)

	bound, _ = InFlight()
	assert.Equal(t, int64(2*(raiseMax+1)), bound)
}

// Test_RaiseBody_ReadsAndChargesPastMaxBody: a request whose cap is raised
// reads a body past MaxBody whole, stated or not, and is charged all of it
// with the room for its decoding cut to what the bound leaves beside it; a
// body past the raised cap stops one byte over it, and one that is not raised
// one byte over MaxBody. The bound is empty once each is released.
func Test_RaiseBody_ReadsAndChargesPastMaxBody(t *testing.T) {
	withRaised(t, time.Second)

	bound, _ := InFlight()

	const size = 3 << 20

	for _, length := range []int64{size, -1} {
		r, m := raisedRequest(t, size, length, raiseLimit)
		assert.Equal(t, int64(raiseLimit), RequestBodyLimit(r))

		var most int64

		m.body = &peekHeld{r: m.body, m: m, most: &most}

		body, err := ReadRequest(r)
		require.NoError(t, err)
		assert.Len(t, body, size, "length %d", length)
		assert.False(t, OverRequest(r, len(body)))
		assert.Equal(t, int64(size), m.held, "the body is charged all it read")

		c := ChargeOf(r.Context())
		covered, err := c.HoldDecode(2 * size)
		require.NoError(t, err)
		assert.Positive(t, covered)

		_, held := InFlight()
		assert.LessOrEqual(t, held, bound)
		assert.LessOrEqual(t, c.decode.Held(), bound-(raiseLimit+1), "decoding fits beside the raised body")

		c.Release()
		assertEmpty(t)
	}

	r, _ := raisedRequest(t, 5<<20, 5<<20, raiseLimit)
	body, err := ReadRequest(r)
	require.NoError(t, err)
	assert.Len(t, body, raiseLimit+1)
	assert.True(t, OverRequest(r, len(body)))
	ChargeOf(r.Context()).Release()

	r, _ = raisedRequest(t, size, size, 0)
	body, err = ReadRequest(r)
	require.NoError(t, err)
	assert.Len(t, body, raiseMax+1)
	assert.True(t, OverRequest(r, len(body)))
	ChargeOf(r.Context()).Release()

	assertEmpty(t)
}

// Test_RaiseBody_HoldsAtRaisedBody: a raise past RaisedBody is cut to it, one
// within MaxBody changes nothing, and with no MaxBody there is no cap to
// raise.
func Test_RaiseBody_HoldsAtRaisedBody(t *testing.T) {
	withRaised(t, time.Second)

	r, _ := raisedRequest(t, 0, -1, 2*raiseLimit)
	assert.Equal(t, int64(raiseLimit), RequestBodyLimit(r))

	r, _ = raisedRequest(t, 0, -1, raiseMax/2)
	assert.Equal(t, int64(raiseMax), RequestBodyLimit(r))

	SetMaxBody(0)

	r, _ = raisedRequest(t, 0, -1, raiseLimit)
	assert.Zero(t, RequestBodyLimit(r))
	assert.False(t, OverRequest(r, 8*raiseLimit))
}

// Test_RaiseBody_ConcurrentBodiesStayInTheBound: raised bodies read and
// decoded at once, stated and not, never hold more than the bound between
// them; each is read whole or refused with ErrBusy, and the bound is empty
// once all are released.
func Test_RaiseBody_ConcurrentBodiesStayInTheBound(t *testing.T) {
	withRaised(t, DefaultBodyWait)

	bound, _ := InFlight()

	const (
		size    = 3 << 20
		readers = 6
	)

	var most atomic.Int64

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

			if _, h := InFlight(); h > most.Load() {
				most.Store(h)
			}
		}
	}()

	var (
		wg   sync.WaitGroup
		read atomic.Int32
	)

	for i := range readers {
		length := int64(size)
		if i%2 == 1 {
			length = -1
		}

		r, _ := raisedRequest(t, size, length, raiseLimit)

		wg.Go(func() {
			c := ChargeOf(r.Context())
			defer c.Release()

			body, err := ReadRequest(r)
			if err != nil {
				assert.ErrorIs(t, err, ErrBusy)

				return
			}

			assert.Len(t, body, size)

			_, err = c.HoldDecode(2 * size)
			if err != nil {
				assert.ErrorIs(t, err, ErrBusy)

				return
			}

			read.Add(1)
		})
	}

	wg.Wait()
	close(stop)
	<-sampled

	assert.Positive(t, read.Load())
	assert.LessOrEqual(t, most.Load(), bound)
	assert.Greater(t, most.Load(), int64(raiseMax+1), "a body is charged past MaxBody")
	assertEmpty(t)
}

// assertEmpty requires the bound to hold nothing and no one to wait on it.
func assertEmpty(t *testing.T) {
	t.Helper()

	_, held := InFlight()
	assert.Zero(t, held)
	assertQueuesEmpty(t)
}

// Test_RaiseBody_UnmeteredBodyPastMaxBody: with the bound off, a body that
// states a length within FreeBody is not metered, and one past a small MaxBody
// whose cap was raised still reads whole; one not raised stops one byte over
// MaxBody.
func Test_RaiseBody_UnmeteredBodyPastMaxBody(t *testing.T) {
	const small, size = 1 << 10, 4 << 10

	SetMaxBody(small)
	SetRaisedBody(raiseLimit)
	SetInFlight(0)
	t.Cleanup(func() {
		SetRaisedBody(0)
		SetMaxBody(DefaultMaxBody)
	})

	require.False(t, Meters(size))

	for _, raise := range []bool{true, false} {
		ctx := WithCharge(t.Context(), new(Charge))
		if raise {
			RaiseBody(ctx, raiseLimit)
		}

		r, err := http.NewRequestWithContext(ctx, http.MethodPost, "/", bytes.NewReader(make([]byte, size)))
		require.NoError(t, err)

		body, err := ReadRequest(r)
		require.NoError(t, err)

		if raise {
			assert.Len(t, body, size)
			assert.False(t, OverRequest(r, len(body)))
		} else {
			assert.Len(t, body, small+1)
			assert.True(t, OverRequest(r, len(body)))
		}
	}
}
