package query

import (
	"math/bits"
	"sync"
)

// The buffers of large responses are pooled by size, one sync.Pool per power
// of two from 128 KiB to 16 MiB. A response that outgrows maxSmallBuffer takes
// a buffer big enough for what it needs, so a ReceiveMessage of ten 64 KiB
// bodies, or of one 1 MiB body, allocates nothing for its buffer once the
// pools are warm. Before them, a pooled Writer dropped any buffer over 64 KiB,
// and each body of a batch regrew it: about 3 MB allocated for a 650 KB
// response, which at a small heap meant a collection every few calls.
//
// What the pools retain: only the buffer a response ended in goes back, after
// the response's last Write returned (putWriter); one it outgrew on the way is
// dropped (Writer.grow). A new buffer is a quarter larger than what it must
// hold, so a pooled buffer is at most about 1.25 times the response it last
// held. sync.Pool lets go of what it holds over two collections, so a server
// that stops answering with large responses holds none of these buffers two
// collections later, and the runtime collects at least every two minutes.
// While busy, the pools hold about one buffer per response in flight at once
// since the last collection. A buffer past 32 MiB is never pooled.
const (
	// maxSmallBuffer is the largest buffer a pooled Writer keeps as its own.
	maxSmallBuffer = 1 << 16
	// minLargeShift and maxLargeShift are the log2 of the smallest and largest
	// class of the large-buffer pools.
	minLargeShift = 17
	maxLargeShift = 24
)

var largePools [maxLargeShift - minLargeShift + 1]sync.Pool

// takeLarge returns an empty buffer that holds at least need bytes. It looks
// in the class need falls in and every class above it, so the first spill of a
// response that will grow to 1 MiB finds the buffer the last such response
// ended in. With none pooled, it allocates a quarter more than need.
func takeLarge(need int) []byte {
	for shift := max(bits.Len(uint(need))-1, minLargeShift); shift <= maxLargeShift; shift++ {
		p, ok := largePools[shift-minLargeShift].Get().(*[]byte)
		if !ok {
			continue
		}

		if cap(*p) >= need {
			return (*p)[:0]
		}

		// Only the class need falls in can hold a buffer shorter than need.
		largePools[shift-minLargeShift].Put(p)
	}

	return make([]byte, 0, max(need+need/4, 1<<minLargeShift))
}

// putLarge files buf under the largest class its capacity covers, so that a
// buffer taken from a class holds at least the class's size.
func putLarge(buf []byte) {
	shift := bits.Len(uint(cap(buf))) - 1
	if shift < minLargeShift || shift > maxLargeShift {
		return
	}

	buf = buf[:0]
	largePools[shift-minLargeShift].Put(&buf)
}
