package query

import (
	"strings"
	"testing"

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

// A later response that spills past maxSmallBuffer takes the held buffer, the
// largest that fits, rather than allocating.
//
//nolint:paralleltest // shares largeBuffers
func Test_takeLarge_takesTheLargestHeldBuffer(t *testing.T) {
	isolate(t)

	putLarge(make([]byte, 0, 200<<10))
	putLarge(make([]byte, 0, 1300<<10))
	putLarge(make([]byte, 0, 300<<10))

	buf := takeLarge(150 << 10)

	assert.Equal(t, 1300<<10, cap(buf))
	assert.Empty(t, buf)

	caps, held := heldLarge()
	assert.ElementsMatch(t, []int{200 << 10, 300 << 10}, caps)
	assert.Equal(t, 500<<10, held)
	assert.Equal(t, 300<<10, cap(takeLarge(250<<10)), "a need only one held buffer fits")
	assert.Equal(t, (400<<10)+(100<<10), cap(takeLarge(400<<10)), "a need no held buffer fits allocates a quarter more")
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
