package query

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// drainLarge empties every large-buffer pool.
func drainLarge() {
	for i := range largePools {
		for largePools[i].Get() != nil { //nolint:revive // draining is the body
		}
	}
}

// A batch response grows through several large buffers on its way to 1 MiB.
// Only the one it ends in may go back to the pools, and that one may be at
// most a quarter larger than the response: a buffer left in every class it
// passed through, or one twice its size, is memory the server holds while
// busy. The test reads the package's pools, so it does not run in parallel
// with the tests that fill them.
//
//nolint:paralleltest // see above
func Test_putWriter_poolsOnlyTheBufferAResponseEndsIn(t *testing.T) {
	drainLarge()

	w := getWriter(Options{})
	for range 10 {
		w.String("Body", strings.Repeat("a", 110<<10))
	}

	length, capacity := len(w.buf), cap(w.buf)
	putWriter(w)

	require.Greater(t, length, 1<<20)
	assert.LessOrEqual(t, capacity, length+length/4, "the buffer the response ended in")

	for shift := minLargeShift; shift < 20; shift++ {
		assert.Nil(t, largePools[shift-minLargeShift].Get(), "class 1<<%d holds a buffer the response outgrew", shift)
	}

	drainLarge()
}
