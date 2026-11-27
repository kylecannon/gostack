package gateway

import (
	"errors"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

// unreadDrain is how long net/http may read what is left of a request's body
// that its handler did not read to the end. A client that sends its whole body
// sends the rest within it, and keeps its connection; one that stopped sending
// gets the answer when it passes, with Connection: close, and gives back its
// connection and goroutine.
const unreadDrain = time.Second

// unreadBody follows whether a request's body was read to its end, so that the
// read net/http makes of the rest has a deadline (boundUnread). net/http reads
// up to 256 KiB of what a handler left, looking for the end of the body, when
// the answer's head is first written and, for a body it did not ask a 100
// Continue for, again after the answer, with no deadline of its own: an S3
// PutObject to a bucket that does not exist, which is answered before its body
// is read, waited on a client that had stopped for as long as the client kept
// the connection (SQ-320). That same read finds the last chunk of an HTTP
// chunked body after an xml document, so no decoder has to read past what it
// decodes for its connection to be kept. It is the one tracker of a request's
// body: S3 asks it (RequestBodyUnread) whether the client may still be sending.
// It is a field of call, so following a body allocates nothing.
//
// Read runs on whatever goroutine reads the body, and remains on the one that
// writes the answer, so its state is atomic.
type unreadBody struct {
	src    io.ReadCloser
	length int64 // the stated length, or -1
	read   atomic.Int64
	ended  atomic.Bool
	// timedOut is whether a read passed the connection's read deadline: the
	// body's idle timeout (protocol.ErrBodyIdle), which leaves the deadline in
	// the past. Any other failure, a gzip, json or xml body that does not
	// decode or a client that went away, leaves the deadline to boundUnread.
	timedOut atomic.Bool
}

func (b *unreadBody) Read(p []byte) (int, error) {
	n, err := b.src.Read(p)

	read := b.read.Add(int64(n))

	switch {
	case errors.Is(err, io.EOF) || (b.length >= 0 && read >= b.length):
		b.ended.Store(true)
	case errors.Is(err, os.ErrDeadlineExceeded):
		b.timedOut.Store(true)
	default:
		// More of the body is to come, or the read failed with the deadline
		// still boundUnread's to set.
	}

	return n, err
}

func (b *unreadBody) Close() error {
	return b.src.Close()
}

// follow makes b follow r's body, for an HTTP/1.x request. An unread HTTP/2
// body ends with its stream, not the connection, and net/http does not wait
// for it, so an HTTP/2 body is not followed. Nor is one of length zero, which
// HTTP/2 gives a request that has no body. A chunked body states no length
// (-1) and is followed.
func (b *unreadBody) follow(r *http.Request) {
	if r.Body == nil || r.Body == http.NoBody || r.ProtoMajor >= 2 || r.ContentLength == 0 {
		return
	}

	b.src, b.length = r.Body, r.ContentLength
	r.Body = b
}

// remains reports whether the request has a body that was not read to its end.
func (b *unreadBody) remains() bool {
	return b != nil && b.src != nil && !b.ended.Load()
}

// RequestBodyUnread reports whether the request's body was not read to its
// end, so its client may still be sending. A service that writes its answer
// through a connection it took with Hijack finds it through Unwrap, by this
// method alone, and reads what is left before it closes the connection.
func (w *statusWriter) RequestBodyUnread() bool {
	return w.body.remains()
}

// boundUnread sets the read deadline unreadDrain ahead when the request's body
// remains unread, so the read net/http makes of the rest is bounded: the rest
// arrives within it and the connection is kept, or it does not and net/http
// sends the answer with Connection: close and closes the connection after it.
//
// It is the one owner of that deadline, and runs twice. First when the answer
// starts (WriteHeader, Write or Flush), because an answer flushed before its
// handler ends has net/http read the rest there and then. Then last, when the
// handler has ended by returning, panicking or calling runtime.Goexit, after
// the request's charge is given back: the body's meter clears its own deadline
// then (BodyMeter.IdleBy), and an answer held until the handler ends is
// written after this. No handler reads its body once its answer has started,
// and when net/http reads the rest to its end it clears the deadline itself
// before it watches the connection for the client going away.
//
// A body whose read timed out keeps the deadline it timed out under, which is
// past, so the connection closes at once with no further unreadDrain. With
// more than 256 KiB of a stated length left, net/http reads none of it: it
// half-closes the connection at once and closes it 500 ms later
// (rstAvoidanceDelay), and the deadline is not reached. A taken connection, or
// a writer that has no deadline, has nothing for net/http to read.
func (w *statusWriter) boundUnread() {
	if !w.body.remains() || w.body.timedOut.Load() {
		return
	}

	_ = http.NewResponseController(w.ResponseWriter).SetReadDeadline(time.Now().Add(unreadDrain))
}
