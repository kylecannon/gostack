package protocol

import (
	"context"
	"net/http"
	"sync/atomic"
)

var (
	raisedBody atomic.Int64
	// raisedPool is the raised bound (setRaisedPool), or nil.
	raisedPool atomic.Pointer[bodyPool]
)

// SetRaisedBody declares limit, the largest cap any operation raises its
// request's body to (RaiseBody), or zero for none. Start-up calls it once,
// after SetMaxBody and before SetInFlight, which sets the raised bound from
// it; a test that changes it puts the old value back.
func SetRaisedBody(limit int64) {
	raisedBody.Store(max(limit, 0))
}

// RaisedBody is what SetRaisedBody declared.
func RaisedBody() int64 {
	return raisedBody.Load()
}

// setRaisedPool sets the raised bound, which the bodies RaiseBody raises past
// MaxBody are charged against instead of the in-flight bound: one body at
// RaisedBody and as much again for its decoding. It is off when nothing is
// raised past MaxBody or there is no MaxBody. The in-flight bound and
// heapRoom stay as they are without it, so a raised body never takes room
// from the other requests' bodies or from a dense decode while none is read:
// what one may hold of the raised bound is reserved on the heap while it is
// (RaiseBody).
func setRaisedPool() {
	limit, most := RaisedBody(), MaxBody()
	if most == 0 || limit <= most {
		raisedPool.Store(nil)

		return
	}

	share := limit + 1

	raisedPool.Store(&bodyPool{capacity: 2 * share, share: share}) //nolint:mnd // a body and as much again to decode it
}

// RaisedInFlight returns the raised bound and what is charged against it now.
// Both are zero when there is none.
func RaisedInFlight() (bound, held int64) {
	pool := raisedPool.Load()
	if pool == nil {
		return 0, 0
	}

	pool.mu.Lock()
	defer pool.mu.Unlock()

	return pool.capacity, pool.used
}

// RaiseBody lets the request whose context is ctx send a body that is not
// streamed of up to limit bytes, where limit is more than MaxBody: Lambda's
// CreateFunction and UpdateFunctionCode, whose inline zip is up to 50 MiB.
// Lambda calls it once it knows the operation, before the body is read.
// ReadRequest and ReadRequestText then read up to limit and OverRequest
// judges against it. The cap holds at RaisedBody: a larger limit is cut to it.
// It does nothing with no MaxBody (no limit), for a limit within MaxBody, for
// a body that states a length within MaxBody, or for a request the gateway put
// no Charge on.
//
// A metered body (Meters) is moved to the raised bound, which charges it and
// its decoding as the in-flight bound charges any other, and what it may hold
// there, its body and the bound's room for decoding, is reserved on the heap
// (ReserveHeapBeside's account) until the request is released, so a dense
// decode weighs it as another request's reservation. When the heap has no room
// for it RaiseBody moves nothing and raises nothing; it fails as reserveRaised
// does for a body that states its length, and for one that states none, whose
// claim is the whole cap whatever its size, returns nil and leaves it under
// MaxBody. The heap's lock is taken before and apart from the pool's.
func RaiseBody(ctx context.Context, limit int64) error {
	limit = min(limit, RaisedBody())

	most := MaxBody()
	if most == 0 || limit <= most {
		return nil
	}

	c := ChargeOf(ctx)
	if c == nil {
		return nil
	}

	m := c.decode.body
	if m != nil && m.length >= 0 && m.length <= most {
		return nil
	}

	pool := raisedPool.Load()
	if m == nil || m.pool == nil || pool == nil || m.read > FreeBody || m.held > 0 || c.decode.pool != nil {
		c.maxBody = limit

		return nil
	}

	share := min(limit+1, pool.share)
	if m.limit > 0 {
		share = min(share, m.limit+1)
	}

	body := share
	if m.length >= 0 {
		body = min(body, m.length)
	}

	release, err := reserveRaised(body + pool.capacity - pool.bodyShare())
	if err != nil {
		if m.length < 0 {
			// A body that states no length claims the whole cap before its
			// first byte, whatever its size: rather than refuse it, read it
			// as every body was read before RaiseBody, on the in-flight
			// bound under MaxBody.
			return nil
		}

		return err
	}

	c.KeepHeap(release)
	c.maxBody = limit
	m.pool, m.most = pool, share

	return nil
}

// reserveRaised reserves n bytes on the heap for a raised body, beside what
// is reserved already, and returns the release that gives them back and gives
// the dense queue's head its turn. It weighs what is reserved against the room
// (heapRoom) as CheckHeapRoom does, never the heap itself, as the in-flight
// bound does not: what is live stays the dense decodes' to weigh. It takes no
// lane, sheds no queue and runs no collection. It fails with ErrNoHeapRoom
// when n passes the room alone, and with ErrHeapBusy, a throttle, when it fits
// once other requests give theirs back.
func reserveRaised(n int64) (release func(), err error) {
	room := heapRoom()
	if n > room {
		return nil, ErrNoHeapRoom
	}

	heap.mu.Lock()
	defer heap.mu.Unlock()

	if heap.reserved+n > room {
		return nil, ErrHeapBusy
	}

	heap.reserved += n

	return func() {
		heap.mu.Lock()
		heap.reserved -= n
		heap.releases++
		wakeHead()
		heap.mu.Unlock()
	}, nil
}

// bodyLimit is the cap on the body of the request c is the charge of: MaxBody,
// or what RaiseBody raised it to.
func (c *Charge) bodyLimit() int64 {
	limit := MaxBody()
	if limit > 0 && c.maxBody > limit {
		return c.maxBody
	}

	return limit
}

// RequestBodyLimit is the cap on the body of r: MaxBody, or what RaiseBody
// raised it to. Zero means no limit.
func RequestBodyLimit(r *http.Request) int64 {
	if c := ChargeOf(r.Context()); c != nil {
		return c.bodyLimit()
	}

	return MaxBody()
}

// OverRequest reports whether n bytes of the body of r, read by ReadRequest or
// ReadRequestText, are more than its cap allows (RequestBodyLimit). Within
// MaxBody it looks up nothing.
func OverRequest(r *http.Request, n int) bool {
	if !OverBody(n) {
		return false
	}

	limit := RequestBodyLimit(r)

	return limit > 0 && int64(n) > limit
}
