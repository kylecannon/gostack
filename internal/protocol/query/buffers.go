package query

import (
	"runtime"
	"sync"
)

// A response that outgrows maxSmallBuffer takes its buffer from largeBuffers,
// a set of buffers given back by earlier responses, so a ReceiveMessage of ten
// 64 KiB bodies, or of one 1 MiB body, allocates nothing for its buffer while
// one is held. Before it, a pooled Writer dropped any buffer over 64 KiB, and
// each body of a batch regrew it: about 3 MB allocated for a 650 KB response,
// which at a small heap meant a collection every few calls.
//
// What it retains: only the buffer a response ended in is given back, after
// the response's Write returned with no error (sendAndPut); one it outgrew on
// the way, or one whose Write failed, is dropped. A new buffer is a quarter
// larger than what it must hold, and a take gets the smallest held buffer that
// fits. largeBuffers holds at most maxLargeHeld bytes, about three buffers of
// 1 MiB responses, and drops every buffer it holds at the idleCollections-th
// collection after the last take or give. A sync.Pool would instead keep one
// buffer per response in flight at once, and keeps a buffer only in the P that
// gave it back: at 16 concurrent 1 MiB responses that held about 20 MiB, and
// raised the peak memory of those cells by a third over no reuse at all.
//
// The json protocol's buffers drop at the 2nd collection after the last take
// or give. These wait for the 4th because a client that sends ten 1 MiB
// messages between two receives runs about 1.25 collections a cycle, which at
// the 2nd would empty the set on about a quarter of its receives. The
// "Response buffers" entry in docs/architecture.md compares the two sets.
const (
	// maxSmallBuffer is the largest buffer a pooled Writer keeps as its own.
	maxSmallBuffer = 1 << 16
	// minLargeBuffer is the smallest buffer largeBuffers hands out.
	minLargeBuffer = 1 << 17
	// maxLargeHeld bounds the bytes of the buffers largeBuffers holds.
	maxLargeHeld = 4 << 20
	// idleCollections is how many collections in a row with no take or give
	// largeBuffers waits before it drops what it holds.
	idleCollections = 4
)

// largeBuffers holds bufs, held bytes in all. idle counts the collections
// since the last take or give. paused stops the collections from dropping
// buffers, for tests that call dropIdle themselves. armed is whether a
// collection will run sweepLarge: it is while bufs holds a buffer, so that a
// server with nothing held runs no cleanup at each collection. sweeps counts
// the collections that ran sweepLarge, for the tests to see that it stopped.
var largeBuffers struct {
	mu     sync.Mutex
	bufs   [][]byte
	held   int
	idle   int
	paused bool
	armed  bool
	sweeps int
}

// takeLarge returns an empty buffer that holds at least need bytes: the
// smallest held one that does, so that a 4 MiB buffer is not spent on a
// 130 KiB response while a later 4 MiB one allocates. With none, it allocates
// a quarter more than need.
func takeLarge(need int) []byte {
	largeBuffers.mu.Lock()

	pick := -1
	for i, b := range largeBuffers.bufs {
		if cap(b) >= need && (pick < 0 || cap(b) < cap(largeBuffers.bufs[pick])) {
			pick = i
		}
	}

	if pick >= 0 {
		bufs := largeBuffers.bufs
		buf := bufs[pick]
		last := len(bufs) - 1
		bufs[pick] = bufs[last]
		bufs[last] = nil
		largeBuffers.bufs = bufs[:last]
		largeBuffers.held -= cap(buf)
		largeBuffers.idle = 0
		largeBuffers.mu.Unlock()

		return buf[:0]
	}

	largeBuffers.mu.Unlock()

	return make([]byte, 0, max(need+need/4, minLargeBuffer))
}

// putLarge gives buf back for reuse. It is dropped when it is smaller than
// minLargeBuffer, which a buffer past maxSmallBuffer can be when the appends
// of tags grew it and not grow, or when largeBuffers cannot hold it within
// maxLargeHeld. Only a buffer it keeps counts as a give for the idle count, so
// a stream of buffers it drops does not keep the held ones alive. A kept
// buffer arms the sweep when none is armed.
func putLarge(buf []byte) {
	arm := false

	largeBuffers.mu.Lock()

	if size := cap(buf); size >= minLargeBuffer && largeBuffers.held+size <= maxLargeHeld {
		largeBuffers.bufs = append(largeBuffers.bufs, buf[:0])
		largeBuffers.held += size
		largeBuffers.idle = 0
		arm = !largeBuffers.armed
		largeBuffers.armed = true
	}

	largeBuffers.mu.Unlock()

	if arm {
		armSweep()
	}
}

// gcMark is an object whose collection marks the end of a GC cycle. It holds a
// pointer so that it is not packed with other small objects, whose cleanups
// can then wait on all of them.
type gcMark struct{ _ *byte }

// armSweep runs sweepLarge after the next collection.
func armSweep() {
	runtime.AddCleanup(&gcMark{}, sweepLarge, struct{}{})
}

// sweepLarge is the sweep a collection runs. It waits for the next collection
// while largeBuffers still holds a buffer. With none held it stops, and the
// next kept buffer arms it again: each armed collection allocates the next
// gcMark, which in a process that once gave a buffer back would otherwise go
// on for its life. It disarms in the same critical section that finds the set
// empty, so a putLarge either sees it armed and the buffer it adds keeps it
// so, or sees it disarmed and arms it.
func sweepLarge(struct{}) {
	largeBuffers.mu.Lock()

	largeBuffers.sweeps++
	sweepLocked()

	again := len(largeBuffers.bufs) > 0
	largeBuffers.armed = again

	largeBuffers.mu.Unlock()

	if again {
		armSweep()
	}
}

// sweep does what a collection does to largeBuffers, for a test that stands
// in for one. It leaves armed and sweeps alone: only sweepLarge, which a
// collection runs, may disarm, or a call while a sweep is pending would let
// the next kept buffer start a second.
func sweep() {
	largeBuffers.mu.Lock()
	sweepLocked()
	largeBuffers.mu.Unlock()
}

// sweepLocked runs dropIdle for a collection, unless largeBuffers is paused.
func sweepLocked() {
	if !largeBuffers.paused {
		dropIdleLocked()
	}
}

// dropIdle counts a collection, and drops the buffers held once
// idleCollections have passed with no take or give.
func dropIdle() {
	largeBuffers.mu.Lock()
	dropIdleLocked()
	largeBuffers.mu.Unlock()
}

// dropIdleLocked is dropIdle for a caller that holds largeBuffers.mu.
func dropIdleLocked() {
	largeBuffers.idle++
	if largeBuffers.idle < idleCollections {
		return
	}

	clear(largeBuffers.bufs)
	largeBuffers.bufs = largeBuffers.bufs[:0]
	largeBuffers.held = 0
}
