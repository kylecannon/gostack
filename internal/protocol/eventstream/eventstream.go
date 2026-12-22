// Package eventstream encodes the messages of the AWS event stream format,
// application/vnd.amazon.eventstream, which a response of an operation whose
// output payload is an event stream is made of. Each message is a prelude
// (total length, headers length and their CRC32), the headers, the payload
// and a CRC32 of all that came before, every number big-endian.
//
// Only what a service sends is here: event messages with string headers.
// Decode reads them back, for tests and for clients in this module.
package eventstream

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
)

// ContentType is the Content-Type of a response that carries an event stream.
const ContentType = "application/vnd.amazon.eventstream"

const (
	// preludeLen is the total length, the headers length and the prelude's
	// CRC; crcLen is the message CRC that ends a message.
	preludeLen = 12
	crcLen     = 4
	// typeString is the header value type of a string.
	typeString = 7
	// headerFixed is what a string header adds to its name and value: the
	// name's length byte, the type byte and the value's two length bytes.
	headerFixed = 1 + 1 + 2
	// maxMessage is the longest message MaxPayload and MaxHeaders make.
	maxMessage = MaxPayload + MaxHeaders + preludeLen + crcLen
)

// MaxPayload and MaxHeaders are the longest payload and headers a message
// may carry: botocore 1.42.59's _MAX_PAYLOAD_LENGTH (24 MiB) and
// _MAX_HEADERS_LENGTH (128 KiB), past which its reader refuses the message.
const (
	MaxPayload = 24 * 1024 * 1024
	MaxHeaders = 128 * 1024
)

// ErrTooLarge is a message Append refuses: a payload over MaxPayload, headers
// over MaxHeaders, a header name over 255 bytes or a value over 32767.
var ErrTooLarge = errors.New("event stream message too large")

// Header is one string-valued header of a message.
type Header struct {
	Name, Value string
}

// Message is one message of a stream.
type Message struct {
	Headers []Header
	Payload []byte
}

// Header returns the value of the header name, or "".
func (m *Message) Header(name string) string {
	for _, h := range m.Headers {
		if h.Name == name {
			return h.Value
		}
	}

	return ""
}

// AppendEvent appends to dst the event message of eventType with payload,
// whose Content-Type is contentType, and returns the extended slice. It
// refuses what Append refuses, and then returns dst unchanged.
func AppendEvent(dst []byte, eventType, contentType string, payload []byte) ([]byte, error) {
	return Append(dst, Message{
		Headers: []Header{
			{Name: ":event-type", Value: eventType},
			{Name: ":content-type", Value: contentType},
			{Name: ":message-type", Value: "event"},
		},
		Payload: payload,
	})
}

// Append appends the encoding of m to dst and returns the extended slice. It
// refuses with ErrTooLarge a message a client would refuse, or that the
// format cannot say, and then returns dst unchanged.
func Append(dst []byte, m Message) ([]byte, error) {
	headersLen := 0

	for _, h := range m.Headers {
		if len(h.Name) > math.MaxUint8 || len(h.Value) > math.MaxInt16 {
			return dst, fmt.Errorf("%w: header %.64s", ErrTooLarge, h.Name)
		}

		headersLen += headerFixed + len(h.Name) + len(h.Value)
	}

	if headersLen > MaxHeaders || len(m.Payload) > MaxPayload {
		return dst, fmt.Errorf("%w: %d bytes of headers and %d of payload", ErrTooLarge, headersLen, len(m.Payload))
	}

	total := preludeLen + headersLen + len(m.Payload) + crcLen
	start := len(dst)

	dst = binary.BigEndian.AppendUint32(dst, uint32(total)) //nolint:gosec // bounded by the format
	dst = binary.BigEndian.AppendUint32(dst, uint32(headersLen))
	dst = binary.BigEndian.AppendUint32(dst, crc32.ChecksumIEEE(dst[start:start+8]))

	for _, h := range m.Headers {
		dst = append(dst, byte(len(h.Name))) //nolint:gosec // checked above
		dst = append(dst, h.Name...)
		dst = append(dst, typeString)
		dst = binary.BigEndian.AppendUint16(dst, uint16(len(h.Value))) //nolint:gosec // checked above
		dst = append(dst, h.Value...)
	}

	dst = append(dst, m.Payload...)

	return binary.BigEndian.AppendUint32(dst, crc32.ChecksumIEEE(dst[start:])), nil
}

// ErrMalformed is a message that does not parse or whose CRC does not match.
var ErrMalformed = errors.New("malformed event stream message")

// Decode reads every message of a stream from r until its end. It reads
// string headers only, and fails on any other header type.
func Decode(r io.Reader) ([]Message, error) {
	var out []Message

	for {
		var prelude [preludeLen]byte

		_, err := io.ReadFull(r, prelude[:])
		if errors.Is(err, io.EOF) {
			return out, nil
		}

		if err != nil {
			return out, fmt.Errorf("%w: prelude: %w", ErrMalformed, err)
		}

		m, err := decodeOne(r, prelude)
		if err != nil {
			return out, err
		}

		out = append(out, m)
	}
}

// decodeOne reads the rest of the message whose prelude was read.
func decodeOne(r io.Reader, prelude [preludeLen]byte) (Message, error) {
	total := binary.BigEndian.Uint32(prelude[0:4])
	headersLen := binary.BigEndian.Uint32(prelude[4:8])

	if crc32.ChecksumIEEE(prelude[:8]) != binary.BigEndian.Uint32(prelude[8:12]) {
		return Message{}, fmt.Errorf("%w: prelude crc", ErrMalformed)
	}

	if total > maxMessage || headersLen > MaxHeaders ||
		uint64(total) < uint64(preludeLen)+uint64(headersLen)+crcLen ||
		uint64(total)-uint64(preludeLen)-uint64(headersLen)-crcLen > MaxPayload {
		return Message{}, fmt.Errorf("%w: length %d with headers of %d", ErrMalformed, total, headersLen)
	}

	buf := make([]byte, total)
	copy(buf, prelude[:])

	_, err := io.ReadFull(r, buf[preludeLen:])
	if err != nil {
		return Message{}, fmt.Errorf("%w: %w", ErrMalformed, err)
	}

	end := total - crcLen
	if crc32.ChecksumIEEE(buf[:end]) != binary.BigEndian.Uint32(buf[end:]) {
		return Message{}, fmt.Errorf("%w: message crc", ErrMalformed)
	}

	headers, err := decodeHeaders(buf[preludeLen : preludeLen+headersLen])
	if err != nil {
		return Message{}, err
	}

	return Message{Headers: headers, Payload: buf[preludeLen+headersLen : end]}, nil
}

// decodeHeaders reads the string headers in b.
func decodeHeaders(b []byte) ([]Header, error) {
	var out []Header

	for len(b) > 0 {
		n := int(b[0])
		if len(b) < 1+n+1+2 {
			return nil, fmt.Errorf("%w: header", ErrMalformed)
		}

		h := Header{Name: string(b[1 : 1+n])}
		b = b[1+n:]

		if b[0] != typeString {
			return nil, fmt.Errorf("%w: header %s has type %d", ErrMalformed, h.Name, b[0])
		}

		vl := int(binary.BigEndian.Uint16(b[1:3]))
		b = b[3:]

		if len(b) < vl || vl > math.MaxInt16 {
			return nil, fmt.Errorf("%w: header %s value", ErrMalformed, h.Name)
		}

		h.Value = string(b[:vl])
		b = b[vl:]
		out = append(out, h)
	}

	return out, nil
}
