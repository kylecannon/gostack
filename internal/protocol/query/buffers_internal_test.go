package query

import (
	"errors"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests here share largeBuffers, so none runs in parallel.

// isolate empties largeBuffers and pauses its sweeps until t ends, so that a
// collection in the middle of a test drops nothing; the tests call dropIdle
// where they mean a collection to happen.
func isolate(t *testing.T) {
	t.Helper()

	largeBuffers.mu.Lock()
	largeBuffers.paused = true
	largeBuffers.mu.Unlock()

	resetLarge()

	t.Cleanup(func() {
		resetLarge()

		largeBuffers.mu.Lock()
		largeBuffers.paused = false
		largeBuffers.mu.Unlock()
	})
}

// resetLarge empties largeBuffers.
func resetLarge() {
	for range idleCollections {
		dropIdle()
	}
}

// heldLarge returns the capacities of the buffers largeBuffers holds, and
// their sum as it counts it.
func heldLarge() (caps []int, held int) {
	largeBuffers.mu.Lock()
	defer largeBuffers.mu.Unlock()

	for _, b := range largeBuffers.bufs {
		caps = append(caps, cap(b))
	}

	return caps, largeBuffers.held
}

// A batch response grows through several large buffers on its way to 1 MiB.
// Only the one it ends in may be given back, and that one may be at most a
// quarter larger than the response: a buffer kept for every size a response
// passed through, or one twice its size, is memory the server holds while
// busy.
//
//nolint:paralleltest // shares largeBuffers
func Test_putWriter_keepsOnlyTheBufferAResponseEndsIn(t *testing.T) {
	isolate(t)

	w := getWriter(Options{})
	for range 10 {
		w.String("Body", strings.Repeat("a", 110<<10))
	}

	length := len(w.buf)
	putWriter(w)

	require.Greater(t, length, 1<<20)

	caps, held := heldLarge()
	require.Len(t, caps, 1, "buffers held after one response")
	assert.LessOrEqual(t, caps[0], length+length/4, "the buffer the response ended in")
	assert.Equal(t, caps[0], held)
}

// A later response that spills past maxSmallBuffer takes a held buffer, the
// smallest that fits, rather than allocating: the larger ones stay for the
// larger responses.
//
//nolint:paralleltest // shares largeBuffers
func Test_takeLarge_takesTheSmallestHeldBufferThatFits(t *testing.T) {
	isolate(t)

	putLarge(make([]byte, 0, 1300<<10))
	putLarge(make([]byte, 0, 200<<10))
	putLarge(make([]byte, 0, 300<<10))

	buf := takeLarge(250 << 10)

	assert.Equal(t, 300<<10, cap(buf))
	assert.Empty(t, buf)

	caps, held := heldLarge()
	assert.ElementsMatch(t, []int{200 << 10, 1300 << 10}, caps)
	assert.Equal(t, 1500<<10, held)
	assert.Equal(t, 200<<10, cap(takeLarge(150<<10)), "the smaller of two that fit")
	assert.Equal(t, (1400<<10)+(350<<10), cap(takeLarge(1400<<10)), "a need no held buffer fits allocates a quarter more")
}

// largeBuffers holds at most maxLargeHeld bytes: 16 concurrent 1 MiB
// responses give back 16 buffers, and all but what fits are dropped.
//
//nolint:paralleltest // shares largeBuffers
func Test_putLarge_holdsAtMostMaxLargeHeld(t *testing.T) {
	isolate(t)

	for range 16 {
		putLarge(make([]byte, 0, 1300<<10))
	}

	caps, held := heldLarge()
	assert.Len(t, caps, maxLargeHeld/(1300<<10))
	assert.LessOrEqual(t, held, maxLargeHeld)

	putLarge(make([]byte, 0, maxLargeHeld+1))

	_, after := heldLarge()
	assert.Equal(t, held, after, "a buffer past maxLargeHeld is never held")
}

// A buffer under minLargeBuffer is never held, though it is past
// maxSmallBuffer: the appends of tags can grow a small buffer there.
//
//nolint:paralleltest // shares largeBuffers
func Test_putLarge_dropsABufferUnderMinLargeBuffer(t *testing.T) {
	isolate(t)

	putLarge(make([]byte, 0, minLargeBuffer-1))

	caps, held := heldLarge()
	assert.Empty(t, caps)
	assert.Zero(t, held)

	putLarge(make([]byte, 0, minLargeBuffer))

	caps, _ = heldLarge()
	assert.Equal(t, []int{minLargeBuffer}, caps)
}

// failingWrite is a ResponseWriter whose Write fails, as one does when an
// HTTP/2 stream is reset mid-body.
type failingWrite struct{ header http.Header }

func (f failingWrite) Header() http.Header     { return f.header }
func (failingWrite) Write([]byte) (int, error) { return 0, errors.New("stream closed") }
func (failingWrite) WriteHeader(int)           {}

// A response whose Write failed gives no buffer back, and not its Writer
// either: the connection may still be reading the one it was given. The test
// swaps in an empty writerPool to see whether a Writer went back to it, and
// repeats the failed Write because under -race a Put is dropped at random.
//
//nolint:paralleltest // shares largeBuffers and writerPool
func Test_WriteResponse_failedWriteGivesNoBufferBack(t *testing.T) {
	isolate(t)

	newWriter := writerPool.New
	writerPool = sync.Pool{}

	t.Cleanup(func() { writerPool = sync.Pool{New: newWriter} })

	body := strings.Repeat("a", 1<<20)
	env := &Envelope{Action: "Receive", Result: "ReceiveResult", RequestID: "r"}
	encode := func(w *Writer) { w.String("Body", body) }

	for range 16 {
		WriteResponse(failingWrite{header: http.Header{}}, env, encode)

		require.Nil(t, writerPool.Get(), "a Writer went back to writerPool after a failed Write")
	}

	caps, held := heldLarge()
	assert.Empty(t, caps, "buffers held after a failed Write")
	assert.Zero(t, held)

	WriteResponse(discardWrite{header: http.Header{}}, env, encode)

	caps, _ = heldLarge()
	require.Len(t, caps, 1, "a Write that succeeds gives its buffer back")
}

// discardWrite is a ResponseWriter that keeps nothing.
type discardWrite struct{ header http.Header }

func (d discardWrite) Header() http.Header       { return d.header }
func (discardWrite) Write(p []byte) (int, error) { return len(p), nil }
func (discardWrite) WriteHeader(int)             {}

// With no test pausing them, the collections themselves drop what largeBuffers
// holds: the cleanup each collection runs arms the one for the next, so
// idleCollections of them in a row with no take or give empty the set.
//
//nolint:paralleltest // shares largeBuffers
func Test_sweep_collectionsDropIdleBuffers(t *testing.T) {
	resetLarge()

	largeBuffers.mu.Lock()
	paused := largeBuffers.paused
	largeBuffers.mu.Unlock()
	require.False(t, paused)

	putLarge(make([]byte, 0, 1<<20))

	caps, _ := heldLarge()
	require.Len(t, caps, 1)

	assert.Eventually(t, func() bool {
		runtime.GC()

		caps, _ := heldLarge()

		return len(caps) == 0
	}, 10*time.Second, 10*time.Millisecond, "collections did not drop an idle buffer")
}

// armedLarge reports whether a collection will run sweepLarge.
func armedLarge() bool {
	largeBuffers.mu.Lock()
	defer largeBuffers.mu.Unlock()

	return largeBuffers.armed
}

// sweepsLarge is how many collections have run sweepLarge.
func sweepsLarge() int {
	largeBuffers.mu.Lock()
	defer largeBuffers.mu.Unlock()

	return largeBuffers.sweeps
}

// Once the collections have emptied the set, they stop running its sweep: a
// sweep armed for good would allocate at every collection of a server that
// gave a buffer back once. Further collections run no sweep at all, whatever
// armed says. The next kept give arms it again, and the collections drop that
// buffer too.
//
//nolint:paralleltest // shares largeBuffers
func Test_sweep_disarmsWhenEmptyAndRearmsOnAKeptGive(t *testing.T) {
	resetLarge()

	largeBuffers.mu.Lock()
	paused := largeBuffers.paused
	largeBuffers.mu.Unlock()
	require.False(t, paused)

	for round := range 2 {
		putLarge(make([]byte, 0, 1<<20))
		require.True(t, armedLarge(), "round %d: a kept give left the sweep disarmed", round)

		assert.Eventually(t, func() bool {
			runtime.GC()

			caps, _ := heldLarge()

			return len(caps) == 0 && !armedLarge()
		}, 10*time.Second, 10*time.Millisecond, "round %d: the sweep stayed armed with nothing held", round)

		sweeps := sweepsLarge()

		assert.Never(t, func() bool {
			runtime.GC()

			return sweepsLarge() != sweeps
		}, 200*time.Millisecond, 10*time.Millisecond, "round %d: a collection ran the sweep with nothing held", round)
	}

	putLarge(make([]byte, 0, minLargeBuffer-1))
	assert.False(t, armedLarge(), "a dropped give armed the sweep")
}

// The buffers go after idleCollections collections in a row with no take or
// give, and a take or give in between starts the count again.
//
//nolint:paralleltest // shares largeBuffers
func Test_dropIdle_dropsAfterIdleCollections(t *testing.T) {
	isolate(t)

	putLarge(make([]byte, 0, 1<<20))
	putLarge(make([]byte, 0, 1<<20))

	for range idleCollections - 1 {
		dropIdle()
	}

	caps, _ := heldLarge()
	require.Len(t, caps, 2, "dropped before idleCollections")

	putLarge(takeLarge(1 << 20))

	for range idleCollections - 1 {
		dropIdle()
	}

	caps, _ = heldLarge()
	require.Len(t, caps, 2, "a take and give did not start the count again")

	dropIdle()

	caps, held := heldLarge()
	assert.Empty(t, caps)
	assert.Zero(t, held)
}

// A give that largeBuffers drops, as too small or past maxLargeHeld, does not
// start the idle count again: a stream of such gives would otherwise keep the
// held buffers for good.
//
//nolint:paralleltest // shares largeBuffers
func Test_dropIdle_aDroppedGiveDoesNotStartTheCountAgain(t *testing.T) {
	isolate(t)

	putLarge(make([]byte, 0, 1<<20))

	for range idleCollections - 1 {
		dropIdle()
	}

	putLarge(make([]byte, 0, minLargeBuffer-1))
	putLarge(make([]byte, 0, maxLargeHeld))

	caps, _ := heldLarge()
	require.Len(t, caps, 1, "a give past maxLargeHeld or under minLargeBuffer was kept")

	dropIdle()

	caps, held := heldLarge()
	assert.Empty(t, caps, "a dropped give started the idle count again")
	assert.Zero(t, held)
}

// The sweep a collection runs drops nothing while a test has largeBuffers
// paused: a test's buffers are dropped only by the dropIdle it calls.
//
//nolint:paralleltest // shares largeBuffers
func Test_sweep_dropsNothingWhilePaused(t *testing.T) {
	isolate(t)

	putLarge(make([]byte, 0, 1<<20))

	for range idleCollections {
		sweep()
	}

	caps, _ := heldLarge()
	assert.Len(t, caps, 1)
}
