package protocol

import (
	"context"
	"net/http"
	"sync/atomic"
)

var raisedBody atomic.Int64

// SetRaisedBody declares limit, the largest cap any operation raises its
// request's body to (RaiseBody), or zero for none. Start-up calls it once,
// after SetMaxBody and before SetInFlight, which fits the bound to it as it
// does to MaxBody; a test that changes it puts the old value back.
func SetRaisedBody(limit int64) {
	raisedBody.Store(max(limit, 0))
}

// RaisedBody is what SetRaisedBody declared.
func RaisedBody() int64 {
	return raisedBody.Load()
}

// RaiseBody lets the request whose context is ctx send a body that is not
// streamed of up to limit bytes, where limit is more than MaxBody: Lambda's
// CreateFunction and UpdateFunctionCode, whose inline zip is up to 50 MiB. The
// gateway calls it once it knows the operation, before the body is read.
// ReadRequest and ReadRequestText then read up to limit and OverRequest
// judges against it, and the body's meter charges it up to limit and one byte,
// with the room for its decoding cut to what the bound leaves beside it. The
// cap holds at RaisedBody: a larger limit is cut to it. It does nothing with no
// MaxBody (no limit), for a limit within MaxBody, or for a request the gateway
// put no Charge on.
func RaiseBody(ctx context.Context, limit int64) {
	limit = min(limit, RaisedBody())

	most := MaxBody()
	if most == 0 || limit <= most {
		return
	}

	c := ChargeOf(ctx)
	if c == nil {
		return
	}

	c.maxBody = limit

	m := c.decode.body
	if m == nil || m.pool == nil || m.read > FreeBody {
		return
	}

	share := min(limit+1, m.pool.capacity/2) //nolint:mnd // a body and as much again for its decoding
	if m.limit > 0 {
		share = min(share, m.limit+1)
	}

	m.most = max(m.most, share)
	c.decode.share = m.most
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
