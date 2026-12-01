package query

import (
	"math/bits"
	"sync"
)

// The buffers of large responses are pooled by size, one sync.Pool per power
// of two from 128 KiB to 16 MiB. A response that outgrows maxSmallBuffer takes
// one big enough for what it needs, so a ReceiveMessage of ten 64 KiB bodies,
// or of one 1 MiB body, allocates nothing for its buffer once the pools are
// warm. Before them, a pooled Writer dropped any buffer over 64 KiB, and each
// body of a batch regrew it: about 3 MB allocated for a 650 KB response, which
// at a small heap meant a collection every few calls.
//
// What the pools retain: a buffer goes back after the response's last Write
// returned (putWriter), and sync.Pool lets go of what it holds over two
// collections. So a server that stops answering with large responses holds
// none of these buffers two collections later, and the runtime collects at
// least every two minutes. While busy, a pool holds about as many buffers as
// were in use at once since the last collection, each under twice its class
// and so under 32 MiB. A buffer past 32 MiB is never pooled.
const (
	// maxSmallBuffer is the largest buffer a pooled Writer keeps as its own.
	maxSmallBuffer = 1 << 16
	// minLargeShift and maxLargeShift are the log2 of the smallest and largest
	// class of the large-buffer pools.
	minLargeShift = 17
	maxLargeShift = 24
)

var largePools [maxLargeShift - minLargeShift + 1]sync.Pool

// takeLarge returns an empty buffer that holds at least need bytes: one of the
// smallest class that does, from its pool or new.
func takeLarge(need int) []byte {
	shift := max(bits.Len(uint(need-1)), minLargeShift)
	if shift > maxLargeShift {
		return make([]byte, 0, need)
	}

	if p, ok := largePools[shift-minLargeShift].Get().(*[]byte); ok {
		return (*p)[:0]
	}

	return make([]byte, 0, 1<<shift)
}

// putLarge files buf under the largest class its capacity covers, so that any
// buffer taken from a class holds the class's size, however it grew.
func putLarge(buf []byte) {
	shift := bits.Len(uint(cap(buf))) - 1
	if shift < minLargeShift || shift > maxLargeShift {
		return
	}

	buf = buf[:0]
	largePools[shift-minLargeShift].Put(&buf)
}
