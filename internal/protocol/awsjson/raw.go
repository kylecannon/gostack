package awsjson

import (
	"bytes"
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"math/bits"
	"net/http"

	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/protocol"
)

// RawMember is a member of a request that its reader leaves as json: a field
// of this type, in a struct the reader decodes in place of the input, takes the
// member's json in place of the input's own field, by Go's rule that the field
// nearer the top wins (DecodeRawWithin).
type RawMember struct {
	// JSON is the member's json, a view of the body with no copy, valid json
	// and valid UTF-8 as the decoder read it; its types are not checked. It is
	// nil for a member that is absent or null. DecodeRawWithin leaves the
	// field it fills unchecked.
	JSON []byte
	// repeated marks a member given twice, both times not null, which
	// decoding the whole body would merge.
	repeated bool
}

// UnmarshalJSONFrom takes the member's json as the decoder has it. The body
// is decoded from a []byte, so the value is a view of it.
func (r *RawMember) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	raw, err := dec.ReadValue()
	if err != nil {
		return err //nolint:wrapcheck // an unmarshaler returns the decoder's error as is
	}

	if raw.Kind() == 'n' {
		// A null sets the member to nil, and a later one starts afresh.
		r.JSON, r.repeated = nil, false

		return nil
	}

	if r.JSON != nil {
		r.repeated = true
	}

	r.JSON = raw

	return nil
}

// DecodeRawWithin is DecodeWithin for an input T with one member left as
// json: the body is decoded into a W, a struct that embeds T and holds a
// RawMember under the member's json name, which name gives, and split returns
// the T, the RawMember and the field of T the member's json goes to. The
// member of T stays nil.
//
// A body that gives the member twice, both times not null, is decoded whole
// as DecodeWithin decodes it, since decoding merges the two, and the field is
// left nil: the input is then the decoded one.
//
// The decoding of the member's json is what a large member costs, so a caller
// that packs it from the json holds the body and one copy, and not a decoded
// one beside them. Where the body is an object that gives the member once, as
// an object, under a name with no escape, and no other member's name has
// one, the member's json is not read by the decoder at all: only its end is
// found, and the rest of the body decoded into the T with null in its place,
// with no W around it, since no RawMember need see the member. The field
// then holds json that is not checked to be valid, which a caller checks as
// it reads it (DecodeMember answers json that is not valid as a body that is
// not), so a body whose member a caller packs is read once.
func DecodeRawWithin[T, W any](
	body []byte, budget int64, hold protocol.DecodeHolder, name string, split func(*W) (*T, *RawMember, *[]byte),
) (*T, bool, *awserr.Error) {
	return decodeCharged(body, budget, hold, func(body []byte) (*T, bool, *awserr.Error) {
		return decodeRaw(body, name, split)
	})
}

// decodeRaw is DecodeLenient with the member split names, under the json
// name name, left as json.
func decodeRaw[T, W any](body []byte, name string, split func(*W) (*T, *RawMember, *[]byte)) (*T, bool, *awserr.Error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return new(T), false, nil
	}

	start, end, ok := memberSpan(body, name)
	if !ok {
		return decodeRawMember(body, split)
	}

	const null = "null"

	rest := make([]byte, 0, len(body)-(end-start)+len(null))
	rest = append(rest, body[:start]...)
	rest = append(rest, null...)
	rest = append(rest, body[end:]...)

	// The rest is decoded into the T itself: the body gives the member once,
	// as null now, so no RawMember need see it.
	w := new(W)
	in, _, field := split(w)

	usedLenient := false
	if json.Unmarshal(rest, in, strict) != nil {
		usedLenient = true

		var zero T

		*in = zero

		if json.Unmarshal(rest, in, lenient) != nil {
			return nil, true, errSerialization()
		}
	}

	*field = body[start:end]

	return in, usedLenient, nil
}

// decodeRawMember decodes body into a W, strictly and then leniently, and
// returns its T with the member's json in the field split names.
func decodeRawMember[T, W any](body []byte, split func(*W) (*T, *RawMember, *[]byte)) (*T, bool, *awserr.Error) {
	usedLenient := false

	w := new(W)
	if json.Unmarshal(body, w, strict) != nil {
		// What the strict pass set is dropped: it can have stopped part way.
		usedLenient = true
		w = new(W)

		if json.Unmarshal(body, w, lenient) != nil {
			return nil, true, errSerialization()
		}
	}

	in, member, field := split(w)
	if member.repeated {
		return DecodeLenient[T](body)
	}

	*field = member.JSON

	return in, usedLenient, nil
}

// memberSpan finds the json of the member name of body, a json object, as
// body[start:end], and reports false when it cannot tell it without decoding
// the body: body is not an object, a name of it holds an escape, which could
// spell name, the member is absent, given twice or not an object, or a value
// is nested deeper than the decoder reads, which decoding refuses. It reads
// only where the values end, not whether they are valid: the decoder reads
// the rest of the body, and the caller the member's json.
//
// Json that is valid is read as the decoder reads it, so the member found is
// the decoder's. Json that is not is either refused here or not valid where
// the decoder or the caller reads it: the strings end where json's do, so the
// null in the member's place is a value of the object wherever the rest of
// the body decodes.
func memberSpan(body []byte, name string) (start, end int, ok bool) {
	i := skipSpace(body, 0)
	if i == len(body) || body[i] != '{' {
		return 0, 0, false
	}

	start = -1

	for i = skipSpace(body, i+1); ; i = skipSpace(body, i+1) {
		if i == len(body) || body[i] != '"' {
			return 0, 0, false
		}

		nameEnd, quoted := skipString(body, i)
		if !quoted {
			return 0, 0, false
		}

		key := body[i+1 : nameEnd-1]
		if bytes.IndexByte(key, '\\') >= 0 {
			return 0, 0, false
		}

		i = skipSpace(body, nameEnd)
		if i == len(body) || body[i] != ':' {
			return 0, 0, false
		}

		i = skipSpace(body, i+1)

		// The body's own object is a level the decoder counts.
		valueEnd, valid := skipValue(body, i, maxDepth-1)
		if !valid {
			return 0, 0, false
		}

		if string(key) == name {
			if start >= 0 || body[i] != '{' {
				return 0, 0, false
			}

			start, end = i, valueEnd
		}

		i = skipSpace(body, valueEnd)
		if i < len(body) && body[i] == '}' {
			break
		}

		if i == len(body) || body[i] != ',' {
			return 0, 0, false
		}
	}

	if skipSpace(body, i+1) != len(body) || start < 0 {
		return 0, 0, false
	}

	return start, end, true
}

// skipSpace returns the offset of the first byte of b from i that is not json
// white space.
func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}

	return i
}

// maxDepth is the deepest the decoder reads json nested, counting the body's
// own object: jsontext refuses a value nested past 10000 levels.
const maxDepth = 10000

// skipValue returns the offset past the json value that starts at b[i], and
// false when it does not end or opens more than levels objects and arrays
// nested: a string, an object or array whose brackets balance, or the bytes of
// a literal or number up to the next delimiter. A value the decoder would
// refuse as nested too deep is refused here, so the null left in its place
// does not hide its depth.
func skipValue(b []byte, i, levels int) (int, bool) {
	if i == len(b) {
		return 0, false
	}

	switch b[i] {
	case '"':
		return skipString(b, i)
	case '{', '[':
		depth := 0

		for i < len(b) {
			switch b[i] {
			case '"':
				end, ok := skipString(b, i)
				if !ok {
					return 0, false
				}

				i = end

				continue
			case '{', '[':
				depth++
				if depth > levels {
					return 0, false
				}
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			default:
				// Any other byte is passed: the brackets alone end the value.
			}

			i++
		}

		return 0, false
	default:
		start := i
		for i < len(b) && !delimiter(b[i]) {
			i++
		}

		return i, i > start
	}
}

// delimiter reports whether c ends a json literal or number.
func delimiter(c byte) bool {
	switch c {
	case ',', '}', ']', ' ', '\t', '\n', '\r':
		return true
	default:
		return false
	}
}

// skipString returns the offset past the json string that opens at b[i], a
// '"', and false when it does not end. In json that is valid a string ends at
// its first quote not escaped, one after an even run of backslashes.
//
// It reads a word at a time up to a quote or a backslash, then a byte at a
// time, passing the byte after a backslash, until two words' worth of bytes
// hold no escape: text dense with escapes is read in the byte loop, which
// costs no call and no word per escape. At the first escape or long run of
// plain words, whichever comes first, it searches for the next quote with
// bytes.IndexByte, and that is the end when it is not escaped: text with no
// quote in it, plain or escaped as boto3 escapes non-ASCII, is passed at the
// search's speed. The search is tried once, so text with many quotes in it is
// not searched again for each.
func skipString(b []byte, i int) (int, bool) {
	const (
		plainRun = 2 * wordBytes
		longRun  = 4
	)

	i++
	text, words, tried := i, 0, false

	for {
		for len(b)-i >= wordBytes {
			w := binary.LittleEndian.Uint64(b[i:])
			quote, slash := w^(ones*'"'), w^(ones*'\\')

			if m := ((quote - ones) &^ quote) | ((slash - ones) &^ slash); m&highs != 0 {
				i += bits.TrailingZeros64(m&highs) / byteBits

				break
			}

			i += wordBytes

			words++
			if words == longRun && !tried {
				tried = true

				if end, ok := quoteEnd(b, text, i); ok {
					return end, true
				}
			}
		}

		if !tried && i < len(b) && b[i] == '\\' {
			tried = true

			if end, ok := quoteEnd(b, text, i); ok {
				return end, true
			}
		}

		for plain := 0; i < len(b) && plain < plainRun; {
			switch b[i] {
			case '"':
				return i + 1, true
			case '\\':
				i += len(`\"`)
				plain = 0
			default:
				i++
				plain++
			}
		}

		if i >= len(b) {
			return 0, false
		}
	}
}

// quoteEnd returns the offset past the first quote of b from i, when a quote
// follows and is not escaped: the backslashes before it, back to text, the
// start of the string's text, are an even run. i is not inside an escape.
func quoteEnd(b []byte, text, i int) (int, bool) {
	q := bytes.IndexByte(b[i:], '"')
	if q < 0 {
		return 0, false
	}

	q += i

	run := 0
	for j := q - 1; j >= text && b[j] == '\\'; j-- {
		run++
	}

	return q + 1, run%2 == 0
}

// DecodeMember reads the json of a member DecodeRawWithin left, into a V, as
// decoding the whole body would have: the strict reading, then the lenient. An
// error is the one a body that does not decode gives.
func DecodeMember[V any](raw []byte) (V, *awserr.Error) {
	var v V

	err := Unmarshal(raw, &v)
	if err != nil {
		var zero V

		return zero, errSerialization()
	}

	return v, nil
}

// errSerialization is the answer to a body that does not decode.
func errSerialization() *awserr.Error {
	return &awserr.Error{
		Code:       codeSerialization,
		Message:    "Start of structure or map found where not expected.",
		StatusCode: http.StatusBadRequest,
		Fault:      awserr.FaultSender,
	}
}
