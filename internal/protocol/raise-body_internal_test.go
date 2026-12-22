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
	// raiseShare is what a raised body is charged at most, and the raised
	// bound's room for its decoding.
	raiseShare = raiseLimit + 1
)

// withRaised sets MaxBody to raiseMax and the raised cap to raiseLimit, and
// the bounds as start-up does, after both; it puts the defaults back.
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
		require.NoError(t, RaiseBody(ctx, limit))
	}

	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "/", http.NoBody)
	require.NoError(t, err)

	r.Body, r.ContentLength = m, length

	return r, m
}

// reserved is what the heap's reservations hold now.
func reserved() int64 {
	heap.mu.Lock()
	defer heap.mu.Unlock()

	return heap.reserved
}

// Test_SetInFlight_KeepsTheBoundBesideTheRaisedOne: the in-flight bound is
// raised to two bodies at MaxBody only, as it is with nothing raised, and the
// raised bound is two bodies at the raised cap. With nothing raised past
// MaxBody, or the in-flight bound off, there is no raised bound.
func Test_SetInFlight_KeepsTheBoundBesideTheRaisedOne(t *testing.T) {
	withRaised(t, time.Second)

	bound, _ := InFlight()
	assert.Equal(t, int64(2*(raiseMax+1)), bound)

	raised, _ := RaisedInFlight()
	assert.Equal(t, int64(2*raiseShare), raised)

	SetRaisedBody(raiseMax)
	SetInFlight(1)

	raised, _ = RaisedInFlight()
	assert.Zero(t, raised)

	SetRaisedBody(raiseLimit)
	SetInFlight(0)

	raised, _ = RaisedInFlight()
	assert.Zero(t, raised)
}

// Test_heapRoom_IsTheSameWithABodyRaised: start-up's bounds at the defaults,
// with Lambda's cap raised or not, leave a dense decode the same room under a
// 512 MiB and a 256 MiB container: the memory limit less the 64 MiB in-flight
// bound and HeapSlack, 323 MiB and 105 MiB.
func Test_heapRoom_IsTheSameWithABodyRaised(t *testing.T) {
	fakeHeap(t, 0, 0)
	t.Cleanup(func() {
		SetRaisedBody(0)
		SetMaxBody(DefaultMaxBody)
		SetInFlight(0)
	})

	SetMaxBody(DefaultMaxBody)

	for _, memory := range []int64{512 << 20, 256 << 20} {
		SetMemoryCap(SoftLimit(memory))

		for _, raised := range []int64{0, 70_167_211} {
			SetRaisedBody(raised)
			SetInFlight(DefaultInFlight)

			assert.Equal(t, SoftLimit(memory)-DefaultInFlight-HeapSlack, heapRoom(), "memory %d, raised %d", memory, raised)
		}
	}
}

// Test_RaiseBody_ReadsAndChargesPastMaxBody: a request whose cap is raised
// reads a body past MaxBody whole, stated or not, and is charged all of it,
// with its decoding, to the raised bound, none to the in-flight bound; what it
// may hold there is reserved on the heap until it is released. A body past
// the raised cap stops one byte over it, and one that is not raised one byte
// over MaxBody. A body that states a length within MaxBody is not raised.
func Test_RaiseBody_ReadsAndChargesPastMaxBody(t *testing.T) {
	withRaised(t, time.Second)

	bound, _ := RaisedInFlight()
	base := reserved()

	const size = 3 << 20

	for _, length := range []int64{size, -1} {
		r, m := raisedRequest(t, size, length, raiseLimit)
		assert.Equal(t, int64(raiseLimit), RequestBodyLimit(r))

		claim := int64(2 * raiseShare)
		if length >= 0 {
			claim = size + raiseShare
		}

		assert.Equal(t, base+claim, reserved(), "length %d: its claim is reserved on the heap", length)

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

		_, held := RaisedInFlight()
		assert.LessOrEqual(t, held, bound)
		assert.Greater(t, held, int64(raiseMax+1), "the body is charged to the raised bound")
		assert.LessOrEqual(t, c.decode.Held(), bound-raiseShare, "decoding fits beside the raised body")

		_, ordinary := InFlight()
		assert.Zero(t, ordinary, "nothing is charged to the in-flight bound")

		c.Release()
		assertEmpty(t)
		assert.Equal(t, base, reserved())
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

	r, m := raisedRequest(t, raiseMax, raiseMax, raiseLimit)
	assert.Equal(t, int64(raiseMax), RequestBodyLimit(r), "a stated length within MaxBody is not raised")
	assert.Same(t, inFlight.Load(), m.pool)
	assert.Equal(t, base, reserved())
	ChargeOf(r.Context()).Release()

	assertEmpty(t)
	assert.Equal(t, base, reserved())
}

// Test_RaiseBody_HoldsAtRaisedBody: a raise past RaisedBody is cut to it, one
// within MaxBody changes nothing, and with no MaxBody there is no cap to
// raise.
func Test_RaiseBody_HoldsAtRaisedBody(t *testing.T) {
	withRaised(t, time.Second)

	r, _ := raisedRequest(t, 0, -1, 2*raiseLimit)
	assert.Equal(t, int64(raiseLimit), RequestBodyLimit(r))
	ChargeOf(r.Context()).Release()

	r, _ = raisedRequest(t, 0, -1, raiseMax/2)
	assert.Equal(t, int64(raiseMax), RequestBodyLimit(r))
	ChargeOf(r.Context()).Release()

	SetMaxBody(0)

	r, _ = raisedRequest(t, 0, -1, raiseLimit)
	assert.Zero(t, RequestBodyLimit(r))
	assert.False(t, OverRequest(r, 8*raiseLimit))
	ChargeOf(r.Context()).Release()
}

// Test_RaiseBody_WeighsTheHeap: a raised body that states its length and whose
// claim passes the heap's room alone is refused as never fitting, and one that
// fits only once another reservation is given back as busy; neither is raised
// or moved. A body that states no length, whose claim is the whole cap, is in
// both cases left under MaxBody on the in-flight bound, as before RaiseBody,
// and reserves nothing. While a raised body holds its reservation a dense
// decode of the whole room is busy, and it fits again once the body is
// released.
func Test_RaiseBody_WeighsTheHeap(t *testing.T) {
	withRaised(t, time.Second)
	fakeHeap(t, 0, 0)

	bound, _ := InFlight()
	// A body stating raiseLimit claims its length and the pool's room for
	// decoding.
	claim := int64(raiseLimit + raiseShare)

	SetMemoryCap(bound + HeapSlack + claim - 1)

	m, ctx := streamBody(t, 0, raiseLimit)
	require.ErrorIs(t, RaiseBody(ctx, raiseLimit), ErrNoHeapRoom)
	assert.Same(t, inFlight.Load(), m.pool, "a refused body stays where it was")
	assert.Equal(t, int64(raiseMax), ChargeOf(ctx).bodyLimit())

	unstatedStaysUnderMaxBody(t)

	const room = 4 * raiseShare

	SetMemoryCap(bound + HeapSlack + room)

	other, err := reserveRaised(room - claim + 1)
	require.NoError(t, err)

	m, ctx = streamBody(t, 0, raiseLimit)
	require.ErrorIs(t, RaiseBody(ctx, raiseLimit), ErrHeapBusy)
	assert.Same(t, inFlight.Load(), m.pool)

	held := reserved()
	unstatedStaysUnderMaxBody(t)
	assert.Equal(t, held, reserved(), "an unstated body left under MaxBody reserves nothing")

	other()

	require.NoError(t, CheckHeapRoom(room))

	r, _ := raisedRequest(t, 0, -1, raiseLimit)
	require.ErrorIs(t, CheckHeapRoom(room), ErrHeapBusy, "a dense decode sees the raised body's reservation")

	ChargeOf(r.Context()).Release()
	require.NoError(t, CheckHeapRoom(room))

	// What is live is not weighed, as it is not for the in-flight bound: a
	// heap that is all live still takes a body whose claim fits the room.
	fakeHeap(t, room, room)
	SetMemoryCap(bound + HeapSlack + room)

	r, _ = raisedRequest(t, 0, -1, raiseLimit)
	ChargeOf(r.Context()).Release()
}

// unstatedStaysUnderMaxBody checks that a body stating no length, which the
// heap has no room to raise, is neither refused nor raised: it stays on the
// in-flight bound under MaxBody.
func unstatedStaysUnderMaxBody(t *testing.T) {
	t.Helper()

	m, ctx := streamBody(t, 0, -1)
	require.NoError(t, RaiseBody(ctx, raiseLimit))
	assert.Same(t, inFlight.Load(), m.pool, "an unstated body with no room stays on the in-flight bound")
	assert.Equal(t, int64(raiseMax), ChargeOf(ctx).bodyLimit(), "and keeps MaxBody")
}

// Test_reserveRaised_TwoBodiesAtLambdasCapUnder512MiB: under a 512 MiB
// container, at the default bounds, two zip calls at Lambda's cap that state
// no length reserve 140,334,424 bytes each beside each other, at once or one
// after the other, and a third at once is busy.
func Test_reserveRaised_TwoBodiesAtLambdasCapUnder512MiB(t *testing.T) {
	fakeHeap(t, 0, 0)
	SetMaxBody(DefaultMaxBody)
	withBound(t, DefaultInFlight, time.Second)
	SetMemoryCap(SoftLimit(512 << 20))

	const claim = 2 * (70_167_211 + 1)

	first, err := reserveRaised(claim)
	require.NoError(t, err)
	first()

	first, err = reserveRaised(claim)
	require.NoError(t, err)

	second, err := reserveRaised(claim)
	require.NoError(t, err)

	_, err = reserveRaised(claim)
	require.ErrorIs(t, err, ErrHeapBusy)

	first()
	second()
	assert.Zero(t, reserved())
}

// Test_RaiseBody_ConcurrentBodiesStayInTheBound: raised bodies read and
// decoded at once, stated and not, never hold more than the raised bound
// between them and nothing of the in-flight bound; each is read whole or
// refused with ErrBusy, and both bounds and the heap's reservations are empty
// once all are released.
func Test_RaiseBody_ConcurrentBodiesStayInTheBound(t *testing.T) {
	withRaised(t, DefaultBodyWait)

	bound, _ := RaisedInFlight()
	base := reserved()

	const (
		size    = 3 << 20
		readers = 6
	)

	var most, ordinary atomic.Int64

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

			if _, h := RaisedInFlight(); h > most.Load() {
				most.Store(h)
			}

			if _, h := InFlight(); h > ordinary.Load() {
				ordinary.Store(h)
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
	assert.Zero(t, ordinary.Load())
	assertEmpty(t)
	assert.Equal(t, base, reserved())
}

// assertEmpty requires the in-flight and raised bounds to hold nothing and no
// one to wait on either.
func assertEmpty(t *testing.T) {
	t.Helper()

	_, held := InFlight()
	assert.Zero(t, held)
	assertQueuesEmpty(t)

	pool := raisedPool.Load()
	if pool == nil {
		return
	}

	pool.mu.Lock()
	defer pool.mu.Unlock()

	assert.Zero(t, pool.used)
	assert.Empty(t, pool.steps)
	assert.Empty(t, pool.growing)
	assert.Empty(t, pool.starting)
	assert.Empty(t, pool.growers)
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
			require.NoError(t, RaiseBody(ctx, raiseLimit))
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
