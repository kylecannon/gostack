package query

import (
	"encoding/base64"
	"math"
	"strconv"
	"sync"

	"github.com/kylecannon/gostack/internal/protocol"
)

const xmlDeclaration = "<?xml version='1.0' encoding='utf-8'?>\n"

// Options configure a Writer.
type Options struct {
	// EscapeQuotes writes a double quote as &quot; in text. SQS responses do;
	// every writer escapes &, < and >, and the carriage return as &#xD;.
	EscapeQuotes bool
}

// Writer appends the XML elements of one response to a buffer. Elements are
// written in call order and nothing is validated, so generated code must open
// and close them in pairs.
type Writer struct {
	buf []byte
	// small is the buffer of up to maxSmallBuffer that a pooled Writer keeps for
	// its next response while buf is a large one (see grow).
	small []byte
	quote bool
}

var writerPool = sync.Pool{New: func() any { return &Writer{} }}

// NewWriter returns a Writer with an empty buffer.
func NewWriter(opts Options) *Writer {
	return &Writer{quote: opts.EscapeQuotes}
}

// Bytes returns what has been written. It is valid until the next write.
func (w *Writer) Bytes() []byte {
	return w.buf
}

// Open writes a start tag.
func (w *Writer) Open(name string) {
	w.buf = append(w.buf, '<')
	w.buf = append(w.buf, name...)
	w.buf = append(w.buf, '>')
}

// Close writes an end tag. An element with no content becomes <name/>, as
// LocalStack's ElementTree writes it; a client reads both forms alike, but a
// test of LocalStack looks for the short one.
func (w *Writer) Close(name string) {
	const tagMarks = 2 // the "<" and ">" around the name of the start tag

	start := len(w.buf) - len(name) - tagMarks
	if start >= 0 && w.buf[start] == '<' && w.buf[len(w.buf)-1] == '>' && string(w.buf[start+1:len(w.buf)-1]) == name {
		w.buf = append(w.buf[:len(w.buf)-1], '/', '>')

		return
	}

	w.buf = append(w.buf, '<', '/')
	w.buf = append(w.buf, name...)
	w.buf = append(w.buf, '>')
}

// String writes <name>value</name>, escaping value.
func (w *Writer) String(name, value string) {
	w.Open(name)
	w.escape(value)
	w.Close(name)
}

// Int writes an integer element.
func (w *Writer) Int(name string, value int64) {
	w.Open(name)
	w.buf = strconv.AppendInt(w.buf, value, decimalBase)
	w.Close(name)
}

// Float writes a floating-point element. NaN and the infinities are written
// as "NaN", "Infinity" and "-Infinity".
func (w *Writer) Float(name string, value float64) {
	w.Open(name)

	switch {
	case math.IsNaN(value):
		w.buf = append(w.buf, "NaN"...)
	case math.IsInf(value, 1):
		w.buf = append(w.buf, "Infinity"...)
	case math.IsInf(value, -1):
		w.buf = append(w.buf, "-Infinity"...)
	default:
		w.buf = strconv.AppendFloat(w.buf, value, 'g', -1, int64Bits)
	}

	w.Close(name)
}

// Bool writes "true" or "false".
func (w *Writer) Bool(name string, value bool) {
	w.Open(name)
	w.buf = strconv.AppendBool(w.buf, value)
	w.Close(name)
}

// Blob writes value in base64.
func (w *Writer) Blob(name string, value []byte) {
	w.Open(name)
	w.grow(base64.StdEncoding.EncodedLen(len(value)))
	w.buf = base64.StdEncoding.AppendEncode(w.buf, value)
	w.Close(name)
}

// Time writes a timestamp in the given format (see TimeISO8601).
func (w *Writer) Time(name string, value *protocol.Time, format string) {
	w.String(name, FormatTime(value, format))
}

// replacementCharacter is U+FFFD in UTF-8.
const replacementCharacter = "�"

func (w *Writer) escape(s string) {
	w.grow(len(s))

	start := 0

	for i := range len(s) {
		var repl string

		switch s[i] {
		case '&':
			repl = "&amp;"
		case '<':
			repl = "&lt;"
		case '>':
			repl = "&gt;"
		case '\r':
			repl = "&#xD;"
		case '"':
			if !w.quote {
				continue
			}

			repl = "&quot;"
		default:
			if s[i] >= ' ' || s[i] == '\t' || s[i] == '\n' {
				continue
			}

			// A C0 control character is not a character of XML 1.0, as text or
			// as a reference (&#x1; is not well-formed either). Like
			// encoding/xml's EscapeText, write U+FFFD in its place.
			repl = replacementCharacter
		}

		// The room taken for s does not cover what a replacement adds.
		w.grow(len(s) - start + len(repl))
		w.buf = append(w.buf, s[start:i]...)
		w.buf = append(w.buf, repl...)
		start = i + 1
	}

	w.buf = append(w.buf, s[start:]...)
}

// grow makes room for n more bytes. A buffer of up to maxSmallBuffer grows as
// append grows it. Past that, appending a large body to a full buffer would
// allocate a copy of everything written so far for each body of a batch, so the
// room comes from the large-buffer pools in buffers.go instead, and the buffer
// it replaces is retired.
func (w *Writer) grow(n int) {
	need := len(w.buf) + n
	if need <= cap(w.buf) || need <= maxSmallBuffer {
		return
	}

	large := append(takeLarge(need), w.buf...)
	w.retire()
	w.buf = large
}

// retire gives up w.buf: a large buffer goes back to its pool, and a small one
// is kept in w.small for the next response of a pooled Writer. Nothing reads
// w.buf after this, as Bytes is valid only until the next write.
func (w *Writer) retire() {
	if cap(w.buf) > maxSmallBuffer {
		putLarge(w.buf)

		return
	}

	w.small = w.buf[:0]
}

// getWriter takes a Writer from the pool. Its buffer is at most
// maxSmallBuffer, as putWriter leaves it.
func getWriter(opts Options) *Writer {
	w, ok := writerPool.Get().(*Writer)
	if !ok {
		w = &Writer{}
	}

	w.buf = w.buf[:0]
	w.quote = opts.EscapeQuotes

	return w
}

// putWriter returns w to the pool once the response it wrote has been sent: the
// callers defer it, so it runs after the Write of the body returned, and an
// http.ResponseWriter does not keep the slice it was given past its Write. A
// large buffer goes back to its own pool, and w keeps the small one it had.
func putWriter(w *Writer) {
	if cap(w.buf) > maxSmallBuffer {
		putLarge(w.buf)
		w.buf = w.small
	}

	w.small = nil
	writerPool.Put(w)
}
