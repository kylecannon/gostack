package protocol

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/kylecannon/gostack/internal/awserr"
)

// DefaultMaxBody is the cap on a request body that is not streamed, when
// GOSTACK_MAX_REQUEST_BODY is not set.
const DefaultMaxBody int64 = 16 << 20

var maxBody = newMaxBody()

func newMaxBody() *atomic.Int64 {
	limit := new(atomic.Int64)
	limit.Store(DefaultMaxBody)

	return limit
}

// MaxBody is how many bytes of a request body that is not streamed gostack
// reads: a form, a json body, an xml document or a blob or string payload. It
// counts decoded bytes, so a gzip bomb stops at this size. Zero means no limit,
// which is LocalStack's behavior. A streamed payload (an S3 object body) never
// has a limit.
func MaxBody() int64 {
	return maxBody.Load()
}

// SetMaxBody sets what MaxBody returns: bytes, or zero for no limit. Start-up
// calls it once from GOSTACK_MAX_REQUEST_BODY, before the gateway serves; a
// test that changes it puts the old value back.
func SetMaxBody(limit int64) {
	maxBody.Store(max(limit, 0))
}

// LimitBody returns r limited to one byte more than MaxBody, so that a caller
// can tell a body of exactly MaxBody bytes from a longer one with OverBody. It
// returns r itself when there is no limit.
func LimitBody(r io.Reader) io.Reader {
	return limitReader(r, MaxBody())
}

// limitReader is LimitBody for a cap of limit bytes, zero for none.
func limitReader(r io.Reader, limit int64) io.Reader {
	if limit == 0 {
		return r
	}

	return io.LimitReader(r, limit+1)
}

// ReadRequest reads the body of r with ReadBody, after it arms the body's meter
// (ArmBody), which is how every reader that buffers a json request body reads
// it. A body the gateway does not meter (Meters) has no meter to arm. It reads
// up to the request's cap (RequestBodyLimit); check the result with
// OverRequest.
func ReadRequest(r *http.Request) ([]byte, error) {
	if put, ok := r.Body.(*putBack); ok && put.Len() == len(put.body) {
		return put.body, put.err
	}

	limit := armRequest(r, TextDecode)
	full, last, err := readBuffers(r.Body, r.ContentLength, limit, make([][]byte, 0, fullBuffers))

	return joinBody(full, last), err
}

// PutBack puts body and err, what ReadRequest returned for r, back on r, so the
// next ReadRequest returns them as they are, without reading or copying the
// body again, and any other reader reads body and then err.
func PutBack(r *http.Request, body []byte, err error) {
	r.Body = &putBack{Reader: bytes.NewReader(body), body: body, err: err, rest: r.Body}
}

// putBack is a request body PutBack put back.
type putBack struct {
	*bytes.Reader

	body []byte
	err  error
	rest io.Closer
}

func (b *putBack) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if errors.Is(err, io.EOF) && b.err != nil {
		return n, b.err
	}

	return n, err //nolint:wrapcheck // io.Reader: the error of the Read it delegates to.
}

func (b *putBack) Close() error {
	return b.rest.Close()
}

// ReadRequestText is ReadRequest for a reader that wants the body as text, read
// with ReadBodyText, and whose decoding holds plan bytes for each of its bytes
// (FormDecode for a query form).
func ReadRequestText(r *http.Request, plan int64) (string, error) {
	limit := armRequest(r, plan)
	full, last, err := readBuffers(r.Body, r.ContentLength, limit, make([][]byte, 0, fullBuffers))

	return joinText(full, last), err
}

// armRequest arms the meter of r's body and returns the body's cap: MaxBody,
// or what RaiseBody raised it to. A body the gateway does not meter states a
// length no longer than FreeBody; within MaxBody its cap is MaxBody, and
// nothing is looked up.
func armRequest(r *http.Request, plan int64) int64 {
	metered := Meters(r.ContentLength)
	if limit := MaxBody(); !metered && (limit == 0 || r.ContentLength <= limit) {
		return limit
	}

	c := ChargeOf(r.Context())
	if c == nil {
		return MaxBody()
	}

	if metered {
		c.arm(plan)
	}

	return c.bodyLimit()
}

// endRoom is ReadBody's room past a stated length: a read into it that finds
// the end shows the body kept to its length without growing the buffer.
const endRoom = 1

// wholeBody bounds the stated lengths ReadBody reads into one buffer of their
// own: a length under it, 131,071 bytes at most.
const wholeBody = 2 * FreeBody

// ReadBody reads r through LimitBody. A body that states a length under
// wholeBody, and within MaxBody when there is one, is read into one buffer of
// that length and one byte, so it is
// never copied: a client that states 131,071 bytes and sends nothing holds
// 128 KiB. Any other body is read in buffers sized by the bytes that arrive:
// the first holds FreeBody bytes at most, and each next one as many as have
// arrived so far, but no more than the stated length still to come (plus one
// byte, to see the end) while the body keeps to it, and never past one byte
// more than MaxBody. So a client that states 16 MiB and sends one byte holds
// FreeBody, and what such a body holds while reading is at most twice what
// arrived. A body that fills more than the first buffer is copied once, at its
// end, into one of its own length, so it allocates about twice its length in
// all, as io.ReadAll does. Check the result with OverBody.
func ReadBody(r io.Reader, length int64) ([]byte, error) {
	full, last, err := readBuffers(r, length, MaxBody(), make([][]byte, 0, fullBuffers))

	return joinBody(full, last), err
}

// joinBody is full and then last in one buffer: last itself when full is
// empty.
func joinBody(full [][]byte, last []byte) []byte {
	if len(full) == 0 {
		return last
	}

	body := make([]byte, 0, bodySize(full, last))
	for _, b := range full {
		body = append(body, b...)
	}

	return append(body, last...)
}

// ReadBodyText is ReadBody for a reader that parses the body as text: a body
// that fills more than the first buffer is copied once, at its end, into the
// string itself, so the text costs no copy past ReadBody's. A body within the
// first buffer (FreeBody bytes, or a stated length under wholeBody) is copied
// into its string.
func ReadBodyText(r io.Reader, length int64) (string, error) {
	full, last, err := readBuffers(r, length, MaxBody(), make([][]byte, 0, fullBuffers))

	return joinText(full, last), err
}

// joinText is joinBody for a reader that wants the body as text.
func joinText(full [][]byte, last []byte) string {
	if len(full) == 0 {
		return string(last)
	}

	var text strings.Builder

	text.Grow(bodySize(full, last))

	for _, b := range full {
		text.Write(b)
	}

	text.Write(last)

	return text.String()
}

// fullBuffers is how many buffers a caller of readBuffers has room for on its
// stack: a body at the default cap fills nine before its last.
const fullBuffers = 10

// readBuffers reads r as ReadBody describes, up to limit, the body's cap (zero
// for none). It appends the buffers it filled before the last to full, which
// the caller makes with room for fullBuffers so that it stays on the caller's
// stack, and returns them and the last.
func readBuffers(r io.Reader, length, limit int64, full [][]byte) ([][]byte, []byte, error) {
	if length < 0 || (limit > 0 && length > limit) {
		length = -1
	}

	// A stated length under wholeBody sizes the one buffer (see ReadBody).
	// The length is compared before endRoom is added, so the largest int64,
	// which no limit turned to -1 when MaxBody is 0, cannot wrap.
	first := int64(FreeBody)
	if length >= 0 && length < wholeBody {
		first = length + endRoom
	}

	buf := make([]byte, 0, first)
	r = limitReader(r, limit)

	have := 0 // the bytes in full

	for {
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]

		if errors.Is(err, io.EOF) {
			return full, buf, nil
		}

		if err != nil {
			return full, buf, err
		}

		if len(buf) < cap(buf) {
			continue
		}

		if limit > 0 && int64(have+len(buf)) > limit {
			return full, buf, nil
		}

		full = append(full, buf)
		have += len(buf)
		buf = make([]byte, 0, nextSize(have, length, limit))
	}
}

// bodySize is how many bytes full and then last hold.
func bodySize(full [][]byte, last []byte) int {
	size := len(last)
	for _, b := range full {
		size += len(b)
	}

	return size
}

// nextSize is the capacity of the buffer ReadBody reads into once have bytes
// have filled the ones before it: have again, but no more than the stated
// length still to come while the body is shorter, and never past one byte more
// than limit in all.
func nextSize(have int, length, limit int64) int {
	next := int64(have)
	if length >= 0 && int64(have) < length {
		next = min(next, length-int64(have)+endRoom)
	}

	if limit > 0 {
		next = min(next, limit+1-int64(have))
	}

	return int(next)
}

// OverBody reports whether n bytes, read through LimitBody, are more than
// MaxBody allows.
func OverBody(n int) bool {
	limit := MaxBody()

	return limit > 0 && int64(n) > limit
}

// BodyTooLarge is the answer of a json service to a request body over MaxBody:
// 413 RequestEntityTooLarge, with a message that names the limit in bytes and
// the variable that sets it. LocalStack has no cap, so no image answer exists.
func BodyTooLarge() *awserr.Error {
	return &awserr.Error{
		Code: "RequestEntityTooLarge",
		Message: fmt.Sprintf("The request body is over the limit of %d bytes. "+
			"GOSTACK_MAX_REQUEST_BODY sets the limit.", MaxBody()),
		StatusCode: http.StatusRequestEntityTooLarge, Fault: awserr.FaultSender,
	}
}
