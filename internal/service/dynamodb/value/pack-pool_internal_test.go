package value

import (
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_Pack_reuses_a_large_items_buffer: Pack returns the buffer it made for an
// item over packOwnBuffer to the pool, so packing the next large item
// allocates only its copy, not a second buffer of the item's size. The race
// detector drops a quarter of the pool's puts on purpose, which averages about
// 5 times packOwnBuffer a call with the reuse and 8 without, so the bound holds
// in both builds.
func Test_Pack_reuses_a_large_items_buffer(t *testing.T) {
	item := Item{"pk": {S: new("k")}, "body": {S: new(strings.Repeat("x", 4*packOwnBuffer))}}

	_, err := Pack(item)
	require.NoError(t, err)

	// A fixed count, not testing.Benchmark, whose count follows -benchtime.
	const calls = 200

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)

	for range calls {
		_, _ = Pack(item)
	}

	runtime.ReadMemStats(&after)

	bytes := int64(after.TotalAlloc-before.TotalAlloc) / calls

	assert.Less(t, bytes, int64(6*packOwnBuffer), "Pack allocated a buffer besides the copy")
}
