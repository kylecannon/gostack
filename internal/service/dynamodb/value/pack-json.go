package value

import (
	"bytes"
	"encoding/base64"
	"slices"
	"strings"
	"unicode/utf8"
)

// JSONPacker packs an item from its json without decoding it into typed
// values, for a restore, whose snapshot holds each item as the encoder writes
// it. It scans the json, checks it as ValidateItem checks an item, and counts
// what the header of a Packed holds; the json is then the packed json as it
// is. It takes only the json Pack itself would write: no space, each string
// quoted as the encoder quotes it, each number and binary in canonical form.
// Any other json, valid or not, it leaves to the caller, who decodes it,
// validates it and packs the item. It keeps its scratch between calls and is
// not safe for concurrent use.
type JSONPacker struct {
	buf []byte
	set [][]byte
	// names are the member names of the maps a PackRequest is inside, and ws
	// the runs of white space it skipped, as start and end offsets.
	names [][]byte
	ws    []int
}

// PackRequest packs the item whose json is raw, the item of a request, which
// the request's reader has checked is valid json, and reports false when it is
// not json whose item ValidateItem accepts that PackRequest can pack. It
// differs from Pack in what a request may do and a snapshot never does: white
// space between tokens, which the Packed leaves out, and the json is refused
// when a map names a member twice, which a decoded request keeps the last of. Everything else is Pack's: json that is
// not as the encoder writes it, a number that is not in canonical form for
// one, goes to the caller, who decodes it and packs the typed item.
//
// The Packed is the one allocation of the item's size: raw is read, and
// copied once, into the string that holds the header and the json. It shares
// no byte of raw.
func (k *JSONPacker) PackRequest(raw []byte) (Packed, bool) {
	if len(raw) == 0 {
		return "", false
	}

	k.names, k.ws = k.names[:0], k.ws[:0]
	defer k.release()

	sc := jsonScan{k: k, s: raw, request: true}

	size, attrs, ok := sc.object(1)

	sc.skipSpace()

	if !ok || sc.i != len(sc.s) {
		return "", false
	}

	var (
		head [packHeaderMax]byte
		out  strings.Builder
	)

	header := appendHeader(head[:0], size, sc.scalars, attrs)

	spaces := 0
	for i := 0; i < len(k.ws); i += 2 {
		spaces += k.ws[i+1] - k.ws[i]
	}

	out.Grow(len(header) + len(raw) - spaces)
	out.Write(header)

	from := 0

	for i := 0; i < len(k.ws); i += 2 {
		out.Write(raw[from:k.ws[i]])
		from = k.ws[i+1]
	}

	out.Write(raw[from:])

	return Packed(out.String()), true
}

// Pack packs the item whose json is raw, and reports false when raw is not
// json Pack would write for an item ValidateItem accepts. The Packed is its
// own: it shares no byte of raw.
func (k *JSONPacker) Pack(raw []byte) (Packed, bool) {
	if len(raw) == 0 {
		return "", false
	}

	defer k.release()

	// The scan only reads raw, which the caller does not change meanwhile.
	sc := jsonScan{k: k, s: raw}

	size, attrs, ok := sc.object(1)
	if !ok || sc.i != len(sc.s) {
		return "", false
	}

	k.buf = appendHeader(k.buf[:0], size, sc.scalars, attrs)
	k.buf = append(k.buf, raw...)

	return Packed(k.buf), true
}

// release drops the views of the json a scan left in the scratch, which a
// scan that refused the json stops without taking off, so the packer pins no
// caller's bytes while it waits.
func (k *JSONPacker) release() {
	clear(k.names)
	clear(k.set)
	k.names, k.set = k.names[:0], k.set[:0]
}

// jsonScan reads the json of one item, s, from s[i], adding up the S and N
// values it meets.
type jsonScan struct {
	k       *JSONPacker
	s       []byte
	i       int
	scalars int
	// request marks the json of a request: white space between tokens is
	// skipped, and noted in k.ws, and a map's names are checked for a repeat.
	request bool
}

// skipSpace passes the white space at i, for a request, and notes it.
func (sc *jsonScan) skipSpace() {
	if !sc.request {
		return
	}

	start := sc.i

	for sc.i < len(sc.s) {
		c := sc.s[sc.i]
		if c != ' ' && c != '\t' && c != '\n' && c != '\r' {
			break
		}

		sc.i++
	}

	if sc.i > start {
		sc.k.ws = append(sc.k.ws, start, sc.i)
	}
}

// next takes c if it is the byte at i.
func (sc *jsonScan) next(c byte) bool {
	sc.skipSpace()

	if sc.i < len(sc.s) && sc.s[sc.i] == c {
		sc.i++

		return true
	}

	return false
}

// word takes w if it comes next.
func (sc *jsonScan) word(w string) bool {
	sc.skipSpace()

	if len(sc.s)-sc.i >= len(w) && string(sc.s[sc.i:sc.i+len(w)]) == w {
		sc.i += len(w)

		return true
	}

	return false
}

// object reads a map of attribute values whose values are at depth, and
// returns its size as ItemSize counts it and its count of attributes.
func (sc *jsonScan) object(depth int) (int, int, bool) {
	if !sc.next('{') {
		return 0, 0, false
	}

	if sc.next('}') {
		return 0, 0, true
	}

	size, count := 0, 0
	base := len(sc.k.names)

	for {
		sc.skipSpace()

		start := sc.i

		n, ok := sc.str()
		end := sc.i

		if !ok || n == 0 || !sc.next(':') {
			return 0, 0, false
		}

		if sc.request {
			// A name quoted as the encoder quotes it is the same name only
			// when its json is.
			sc.k.names = append(sc.k.names, sc.s[start:end])
		}

		v, ok := sc.value(depth)
		if !ok {
			return 0, 0, false
		}

		size += n + v
		count++

		if sc.next('}') {
			return size, count, sc.distinct(base)
		}

		if !sc.next(',') {
			return 0, 0, false
		}
	}
}

// distinct reports whether the names a request's map holds, those of k.names
// from base on, are all different, and takes them off the list.
func (sc *jsonScan) distinct(base int) bool {
	if !sc.request {
		return true
	}

	names := sc.k.names[base:]
	unique := true

	if len(names) > 1 {
		slices.SortFunc(names, bytes.Compare)

		for i := 1; i < len(names); i++ {
			if bytes.Equal(names[i], names[i-1]) {
				unique = false
			}
		}
	}

	clear(names) // the names are views of raw, which the caller reuses
	sc.k.names = sc.k.names[:base]

	return unique
}

// value reads one attribute value at depth and returns its size as Size
// counts it.
func (sc *jsonScan) value(depth int) (int, bool) {
	const (
		containerOverhead = 3
		oneByte           = 1
	)

	if depth > MaxDepth || !sc.next('{') || !sc.next('"') {
		return 0, false
	}

	end := bytes.IndexByte(sc.s[sc.i:], '"')
	if end < 0 {
		return 0, false
	}

	kind := string(sc.s[sc.i : sc.i+end])
	sc.i += end + 1

	if !sc.next(':') {
		return 0, false
	}

	var (
		size int
		ok   bool
	)

	switch kind {
	case TypeS:
		size, ok = sc.str()
		sc.scalars++
	case TypeN:
		size, ok = sc.number()
		sc.scalars++
	case TypeB:
		size, ok = sc.blob()
	case TypeSS:
		size, ok = sc.set(sc.str)
	case TypeNS:
		size, ok = sc.set(sc.number)
	case TypeBS:
		size, ok = sc.set(sc.blob)
	case TypeM:
		var count int

		size, count, ok = sc.object(depth + 1)
		size += containerOverhead + count
	case TypeL:
		size, ok = sc.list(depth + 1)
	case TypeNULL:
		size, ok = oneByte, sc.word("true")
	case TypeBOOL:
		size, ok = oneByte, sc.word("true") || sc.word("false")
	default:
	}

	return size, ok && sc.next('}')
}

// quotedAt reads the json string at i, quotes included, and reports whether
// it has an escape.
func (sc *jsonScan) quotedAt() ([]byte, bool, bool) {
	sc.skipSpace()

	start := sc.i
	if !sc.next('"') {
		return nil, false, false
	}

	escaped := false

	// quote is the next '"' at or after i. It is searched for again only when
	// an escape took it, so a string with many escapes is read in one pass.
	quote := -1

	for {
		if quote < sc.i {
			end := bytes.IndexByte(sc.s[sc.i:], '"')
			if end < 0 {
				return nil, false, false
			}

			quote = sc.i + end
		}

		slash := bytes.IndexByte(sc.s[sc.i:quote], '\\')
		if slash < 0 {
			sc.i = quote + 1

			return sc.s[start:sc.i], escaped, true
		}

		escaped = true
		sc.i += slash + len(`\"`) // the backslash and the byte it escapes

		if sc.i > len(sc.s) || !encoderEscape(sc.s[sc.i-1:]) {
			return nil, false, false
		}
	}
}

// encoderEscape reports whether esc, the json after a backslash, opens an
// escape the encoder writes (canonicalEscapes). quotedAt refuses any other at
// once, so a string the packer would refuse is not read to its end first: a
// client that escapes every non-ASCII rune as \uXXXX, as boto3 does, has its
// item decoded without the packer reading the whole of it before.
func encoderEscape(esc []byte) bool {
	const hexDigits = len("001f")

	switch esc[0] {
	case '"', '\\', 'b', 'f', 'n', 'r', 't':
		return true
	case 'u':
		return len(esc) > hexDigits && controlEscape(esc[1:1+hexDigits])
	default:
		return false
	}
}

// str reads a string the encoder quoted, and returns the length of its text.
// A string with an escape must have each escape as the encoder writes it:
// '"' and '\\' by name, and each byte below 0x20 by name when it has one
// (\b \f \n \r \t) and as \u00xx in lower case otherwise. Only those bytes
// are escaped, so the string then decodes to text that quotes back to it,
// which is read in place.
func (sc *jsonScan) str() (int, bool) {
	quoted, escaped, ok := sc.quotedAt()
	if !ok {
		return 0, false
	}

	inner := quoted[1 : len(quoted)-1]
	if !escaped {
		return len(inner), utf8.Valid(inner)
	}

	// The escapes are ASCII, so the text is valid UTF-8 when the json is.
	size, ok := canonicalEscapes(inner)

	return size, ok && utf8.Valid(inner)
}

// canonicalEscapes reports whether each escape of inner, a json string
// without its quotes, is the one the encoder writes, and returns the length
// of the text it decodes to.
func canonicalEscapes(inner []byte) (int, bool) {
	const (
		named   = len(`\n`) - 1
		unicode = len(`\u001f`) - 1
	)

	size := len(inner)

	for i := 0; i < len(inner); i++ {
		if inner[i] != '\\' {
			continue
		}

		if i+1 == len(inner) {
			return 0, false
		}

		switch inner[i+1] {
		case '"', '\\', 'b', 'f', 'n', 'r', 't':
			size -= named
			i += named
		case 'u':
			if len(inner)-i <= unicode || !controlEscape(inner[i+2:i+2+4]) {
				return 0, false
			}

			size -= unicode
			i += unicode
		default:
			return 0, false
		}
	}

	return size, true
}

// lowerHex are the digits of a \u escape the encoder writes, in order.
const lowerHex = "0123456789abcdef"

// controlEscape reports whether hex, the four digits of a \u escape, are
// those the encoder writes: a byte below 0x20 that has no name, in lower case.
func controlEscape(hex []byte) bool {
	if hex[0] != '0' || hex[1] != '0' || (hex[2] != '0' && hex[2] != '1') {
		return false
	}

	low := strings.IndexByte(lowerHex, hex[3])
	if low < 0 {
		return false
	}

	switch int(hex[2]-'0')<<4 | low {
	case '\b', '\f', '\n', '\r', '\t':
		return false
	default:
		return true
	}
}

// number reads a number in canonical form, and returns its size.
func (sc *jsonScan) number() (int, bool) {
	quoted, escaped, ok := sc.quotedAt()
	if !ok || escaped {
		return 0, false
	}

	text := quoted[1 : len(quoted)-1]

	n, err := ParseNumber(string(text))
	if err != nil || n.String() != string(text) {
		return 0, false
	}

	return n.size(), true
}

// strictBase64 refuses base64 whose padding bits are set, which encodes the
// same bytes as the canonical form.
var strictBase64 = base64.StdEncoding.Strict()

// blobChunkText is the base64 blob decodes at a time, into a buffer on the
// stack: a multiple of 4, so each chunk but the last is whole groups.
const blobChunkText = 512

// blob reads a binary in canonical base64, and returns the length of its
// bytes. The bytes are decoded a chunk at a time and thrown away: only their
// count is kept, so a large binary costs no buffer of its size.
func (sc *jsonScan) blob() (int, bool) {
	quoted, escaped, ok := sc.quotedAt()
	if !ok || escaped {
		return 0, false
	}

	text := quoted[1 : len(quoted)-1]

	var buf [blobChunkText / 4 * 3]byte

	size := 0

	for len(text) > 0 {
		chunk := text[:min(len(text), blobChunkText)]
		text = text[len(chunk):]

		// Padding ends the base64: a chunk before the last that holds
		// some is not one base64 text with the rest.
		if len(text) > 0 && bytes.IndexByte(chunk, '=') >= 0 {
			return 0, false
		}

		n, err := strictBase64.Decode(buf[:], chunk)
		if err != nil {
			return 0, false
		}

		size += n
	}

	return size, true
}

// set reads a set whose elements one reads, and returns their sizes summed.
// A set is not empty and holds no element twice; elements in canonical form
// are equal when their json is.
func (sc *jsonScan) set(one func() (int, bool)) (int, bool) {
	if !sc.next('[') || sc.next(']') {
		return 0, false
	}

	k := sc.k
	k.set = k.set[:0]
	size := 0

	for {
		sc.skipSpace()

		start := sc.i

		n, ok := one()
		if !ok {
			return 0, false
		}

		k.set = append(k.set, sc.s[start:sc.i])
		size += n

		if sc.next(']') {
			break
		}

		if !sc.next(',') {
			return 0, false
		}
	}

	slices.SortFunc(k.set, bytes.Compare)

	unique := true

	for i := 1; i < len(k.set); i++ {
		if bytes.Equal(k.set[i], k.set[i-1]) {
			unique = false
		}
	}

	clear(k.set) // the elements are views of raw, which the caller reuses

	return size, unique
}

// list reads a list whose elements are at depth, and returns its size.
func (sc *jsonScan) list(depth int) (int, bool) {
	const containerOverhead = 3

	if !sc.next('[') {
		return 0, false
	}

	size := containerOverhead
	if sc.next(']') {
		return size, true
	}

	for {
		n, ok := sc.value(depth)
		if !ok {
			return 0, false
		}

		size += n + 1

		if sc.next(']') {
			return size, true
		}

		if !sc.next(',') {
			return 0, false
		}
	}
}
