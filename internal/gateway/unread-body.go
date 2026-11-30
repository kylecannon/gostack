package gateway

import (
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/kylecannon/gostack/internal/protocol"
)

const (
	// unreadIdle is how long the gateway waits for more of a request's body
	// that its handler did not read to the end (readTail). Each read renews
	// it, so a client still sending finishes within unreadTotal and keeps its
	// connection; one that stopped gets the answer when it passes, with
	// Connection: close.
	unreadIdle = time.Second

	// unreadTotal is the longest the gateway reads an unread body for, from
	// its first read, however steadily the client sends: a client sending a
	// byte a second would otherwise hold the answer for as long as its body
	// lasts. The last read's deadline is no later than unreadTotal after the
	// first, so a body still arriving then times out, and net/http sends the
	// answer with Connection: close.
	unreadTotal = 5 * time.Second

	// unreadMax is the most of an unread body the gateway reads, the 256 KiB
	// net/http itself reads past a handler (maxPostHandlerReadBytes).
	unreadMax = 256 << 10
)

// errReadAfterAnswer is what reading a request's body fails with once its
// answer has started: the gateway has read the rest by then (readTail).
var errReadAfterAnswer = errors.New("gateway: the request body was read after its answer started")

// unreadBody follows whether a request's body was read to its end and, when
// its handler answers first, reads the rest itself (readTail). net/http reads
// up to 256 KiB of what a handler left, looking for the end of the body, when
// the answer's head is first written and, for a body it did not ask a 100
// Continue for, again after the answer, with no deadline of its own: an S3
// PutObject to a bucket that does not exist, which is answered before its body
// is read, waited on a client that had stopped for as long as the client kept
// the connection (SQ-320). The gateway reads it instead, under unreadIdle, so
// net/http finds the body at its end and keeps the connection, and the last
// chunk of an HTTP chunked body after an xml document is read with it: no
// decoder has to read past what it decodes. It is the one tracker of a
// request's body: S3 asks it (RequestBodyUnread) whether the client may still
// be sending. It is a field of the status writer, itself one of call, so
// following a body allocates nothing.
//
// It follows the body as sent, below any gzip decoding and below the meter,
// so a body that does not decode is still read to its end. Its flags and count
// are atomic, but that does not make it safe across goroutines: the meter's
// fields, which answerStarts changes (YieldDeadline), are the handler
// goroutine's alone, and the body is read, and its answer started, on that
// goroutine.
type unreadBody struct {
	src    io.ReadCloser
	length int64 // the stated length, or -1
	read   atomic.Int64
	flags  atomic.Uint32 // bodyEnded and the rest, in one word

	// meter is the body's meter, which gives the read deadline up to
	// readTail when the answer starts.
	meter *protocol.BodyMeter
}

// The flags of an unreadBody.
const (
	// bodyEnded is set once the body was read to its end.
	bodyEnded uint32 = 1 << iota
	// bodyAsked is set once the body was read at all: a first read of a body
	// sent with Expect: 100-continue asks the client for it.
	bodyAsked
	// bodyAnswered is set once the answer has started.
	bodyAnswered
	// bodyTimedOut is set once a read passed the connection's read deadline:
	// the meter's idle timeout (protocol.ErrBodyIdle) or readTail's, which
	// leave the deadline in the past. Any other failure, a gzip, json or xml
	// body that does not decode or a client that went away, does not set it.
	bodyTimedOut
	// bodyExpect is set for a body sent with Expect: 100-continue.
	bodyExpect
	// bodyClosing is set for a request whose connection closes after its
	// answer (Request.Close): Connection: close, or HTTP/1.0 without
	// keep-alive. net/http does not read its body before the answer.
	bodyClosing
)

// Read is the handler's read of the body, which fails once the answer has
// started.
func (b *unreadBody) Read(p []byte) (int, error) {
	if b.is(bodyAnswered) {
		return 0, errReadAfterAnswer
	}

	return b.readSrc(p)
}

func (b *unreadBody) Close() error {
	return b.src.Close()
}

func (b *unreadBody) is(flag uint32) bool { return b.flags.Load()&flag != 0 }

func (b *unreadBody) set(flag uint32) { b.flags.Or(flag) }

// readSrc reads the body as sent, and notes how far it has been read.
func (b *unreadBody) readSrc(p []byte) (int, error) {
	if !b.is(bodyAsked) {
		b.set(bodyAsked)
	}

	n, err := b.src.Read(p)

	read := b.read.Add(int64(n))

	switch {
	case errors.Is(err, io.EOF) || (b.length >= 0 && read >= b.length):
		b.set(bodyEnded)
	case errors.Is(err, os.ErrDeadlineExceeded):
		b.set(bodyTimedOut)
	default:
		// More of the body is to come, or the read failed with no deadline
		// passed.
	}

	return n, err
}

// follow makes b follow r's body, for an HTTP/1.x request. An unread HTTP/2
// body ends with its stream, not the connection, and net/http does not wait
// for it, so an HTTP/2 body is not followed. Nor is one of length zero, which
// HTTP/2 gives a request that has no body. A chunked body states no length
// (-1) and is followed. A body decodeContent decodes is followed below its
// decoding, as sent, by the length it states.
func (b *unreadBody) follow(r *http.Request) {
	if r.Body == nil || r.Body == http.NoBody || r.ProtoMajor >= 2 || r.ContentLength == 0 {
		return
	}

	if r.ProtoAtLeast(1, 1) && expectsContinue(r.Header.Get("Expect")) {
		b.set(bodyExpect)
	}

	if r.Close {
		b.set(bodyClosing)
	}

	if gz, ok := r.Body.(*gzipBody); ok && gz.zr == nil && gz.err == nil {
		b.src, b.length = gz.src, gz.stated
		gz.src = b

		return
	}

	b.src, b.length = r.Body, r.ContentLength
	r.Body = b
}

// expectsContinue reports whether an Expect value asks for 100 Continue: it
// holds the token 100-continue, in any case, between commas, spaces or tabs,
// as net/http matches it (hasToken) to decide whether to send one.
func expectsContinue(expect string) bool {
	if expect == "" {
		return false
	}

	for _, token := range strings.FieldsFunc(expect, func(c rune) bool { return c == ',' || c == ' ' || c == '\t' }) {
		if strings.EqualFold(token, "100-continue") {
			return true
		}
	}

	return false
}

// remains reports whether the request has a body that was not read to its end.
func (b *unreadBody) remains() bool {
	return b != nil && b.src != nil && !b.is(bodyEnded)
}

// RequestBodyUnread reports whether the request's body was not read to its
// end, so its client may still be sending. A service that writes its answer
// through a connection it took with Hijack finds it through Unwrap, by this
// method alone, and reads what is left before it closes the connection.
func (w *statusWriter) RequestBodyUnread() bool {
	return w.body.remains()
}

// answerStarts runs at the answer's first byte (WriteHeader of 200 or more,
// Write or Flush), before net/http writes its head, and last, when the handler
// has ended by returning, panicking or calling runtime.Goexit with nothing
// written. From then on the handler reads no more of the body: what remains
// is read here (readTail), under the read deadline the meter gives up. A
// response written through a connection the service took never comes here,
// and its body is not read.
func (w *statusWriter) answerStarts() {
	b := &w.body
	if b.src == nil || b.is(bodyAnswered) {
		return
	}

	b.set(bodyAnswered)
	b.meter.YieldDeadline()

	if !b.is(bodyEnded) && !b.is(bodyTimedOut) {
		b.readTail(http.NewResponseController(w.ResponseWriter))
	}
}

// readTail reads what remains of the body, so that net/http finds it at its
// end and keeps the connection. The connection's read deadline is unreadIdle
// ahead of each read, never past unreadTotal after the first, and cleared at
// the end of the body. A client that sends nothing for unreadIdle, or is still
// sending at unreadTotal, leaves the deadline in the past: net/http's own read
// of the rest fails at once, and it sends the answer with Connection: close
// and closes the connection. That failed read also cancels the request's
// context.
//
// Four bodies are not read, and keep the bound net/http's read had before
// (bound): one with more than unreadMax of its stated length left, which
// net/http does not read but half-closes at once and closes 500 ms later
// (rstAvoidanceDelay); a chunked one with more than unreadMax left, past what
// is read; one sent with Expect: 100-continue and never read, which reading
// would ask the client to send; and one of a request whose connection closes
// after its answer, which net/http answers at once without reading the body
// first, and then reads under the bound. A body whose read timed out keeps the
// deadline it timed out under, which is past. A writer that has no deadline,
// a test's recorder, is not read.
func (b *unreadBody) readTail(rc *http.ResponseController) {
	if b.skipsTail() {
		bound(rc)

		return
	}

	_, err := io.CopyN(io.Discard, tailReader{b: b, rc: rc, end: time.Now().Add(unreadTotal)}, unreadMax+1)

	switch {
	case b.is(bodyEnded):
		_ = rc.SetReadDeadline(time.Time{})
	case b.is(bodyTimedOut), errors.Is(err, http.ErrNotSupported):
		// The window passed with nothing sent, and the deadline stays past;
		// or the writer has no deadline, and nothing was read.
	default:
		// More than unreadMax, or a client that went away.
		bound(rc)
	}
}

// skipsTail reports whether readTail leaves the body to net/http, under bound.
func (b *unreadBody) skipsTail() bool {
	return b.is(bodyClosing) || (b.is(bodyExpect) && !b.is(bodyAsked)) ||
		(b.length >= 0 && b.length-b.read.Load() > unreadMax)
}

// bound sets the read deadline unreadIdle ahead for net/http's read of the
// rest of a body.
func bound(rc *http.ResponseController) {
	_ = rc.SetReadDeadline(time.Now().Add(unreadIdle))
}

// tailReader reads the rest of a body for readTail, with the read deadline
// unreadIdle ahead of each read and never past end (unreadTotal).
type tailReader struct {
	b   *unreadBody
	rc  *http.ResponseController
	end time.Time
}

func (t tailReader) Read(p []byte) (int, error) {
	deadline := time.Now().Add(unreadIdle)
	if deadline.After(t.end) {
		deadline = t.end
	}

	err := t.rc.SetReadDeadline(deadline)
	if err != nil {
		return 0, err //nolint:wrapcheck // the writer's own error: it has no deadline.
	}

	return t.b.readSrc(p)
}
