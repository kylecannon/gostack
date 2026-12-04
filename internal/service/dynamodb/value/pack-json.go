package value

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"math/bits"
	"slices"
	"strings"
	"unicode/utf16"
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
	// names are the member names of the maps a PackRequest is inside, and
	// edits the runs of its json the Packed does not copy as they are.
	names [][]byte
	edits []jsonEdit
	// canon holds the names and set elements of a request that are quoted
	// again, as the encoder quotes them, for comparing.
	canon []byte
}

// jsonEdit is a run of a request's json, s[start:end], that the Packed does
// not copy as it is: white space, which it leaves out, or a string, which it
// quotes again as the encoder quotes the string's text.
type jsonEdit struct {
	start, end int
	requote    bool
}

// maxKeptCanon is the most room for quoted names and set elements a packer
// keeps between calls.
const maxKeptCanon = 64 << 10

// PackRequest packs the item whose json is raw, the item of a request, and
// reports false when it is not json whose item ValidateItem accepts that
// PackRequest can pack. It differs from Pack in what a request may do and a
// snapshot never does: white space between tokens, which the Packed leaves
// out; a string escaped another way than the encoder escapes it, such as a
// rune written \uXXXX, as Python's json.dumps writes each non-ASCII rune,
// which the Packed quotes again as the encoder quotes its text; and the json
// is refused when a map names a member twice, which a decoded request keeps
// the last of. Everything else is Pack's: a number that is not in canonical
// form for one goes to the caller, who decodes it and packs the typed item.
//
// raw need not be valid json, as the request's reader leaves the item unread:
// json PackRequest takes is valid json and valid UTF-8, and it refuses the
// rest.
//
// The Packed is the one allocation of the item's size: raw is read, and
// copied once, into the string that holds the header and the json. It shares
// no byte of raw.
func (k *JSONPacker) PackRequest(raw []byte) (Packed, bool) {
	if len(raw) == 0 {
		return "", false
	}

	k.names, k.edits = k.names[:0], k.edits[:0]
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

	out.Grow(len(header) + len(raw) - sc.shrink)
	out.Write(header)

	from := 0

	for _, e := range k.edits {
		out.Write(raw[from:e.start])

		if e.requote {
			writeCanonical(&out, raw[e.start:e.end])
		}

		from = e.end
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

	if cap(k.canon) > maxKeptCanon {
		k.canon = nil
	}

	k.canon = k.canon[:0]
}

// jsonScan reads the json of one item, s, from s[i], adding up the S and N
// values it meets.
type jsonScan struct {
	k       *JSONPacker
	s       []byte
	i       int
	scalars int
	// request marks the json of a request: white space between tokens is
	// skipped, a string escaped another way than the encoder escapes it is
	// quoted again, both noted in k.edits, and a map's names are checked for
	// a repeat. shrink is how many bytes shorter the edits make the json.
	request bool
	shrink  int
	// quoted is the last string read, a view of s, and requoted marks it
	// escaped another way than the encoder escapes its text.
	quoted   []byte
	requoted bool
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
		sc.k.edits = append(sc.k.edits, jsonEdit{start: start, end: sc.i})
		sc.shrink += sc.i - start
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
		n, ok := sc.str()
		if !ok || n == 0 {
			return 0, 0, false
		}

		if sc.request {
			// A name quoted as the encoder quotes it is the same name only
			// when its json is.
			sc.k.names = append(sc.k.names, sc.quotedView())
		}

		if !sc.next(':') {
			return 0, 0, false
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

	clear(names) // the names are views of raw, which the caller reuses, or of k.canon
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

// quotedString is what scanString read of a json string.
type quotedString struct {
	// end is the offset past the closing quote, text the length of the text
	// the string decodes to, and canon the length of that text quoted as the
	// encoder quotes it, quotes included.
	end, text, canon int
	// escaped marks a string with an escape, and requote one with an escape
	// the encoder writes another way.
	escaped, requote bool
}

// closed completes q for a string whose json between the quotes is inner and
// that ends at end, with escapes less bytes longer than their text and the
// encoder's escapes of it more, and reports whether the text is valid UTF-8.
func (q quotedString) closed(inner []byte, end, less, more int) (quotedString, bool) {
	q.end = end
	q.text = len(inner) - less
	q.canon = len(`""`) + q.text + more

	// The escapes are ASCII, so the text is valid UTF-8 when the json is.
	return q, utf8.Valid(inner)
}

const (
	wordBytes = 8
	byteBits  = 8
	wordOnes  = 0x0101010101010101
	wordHighs = 0x8080808080808080

	// unicodeEscape is the length of \uXXXX, and pairEscape of a surrogate
	// pair, two of them.
	unicodeEscape = len(`\u0000`)
	pairEscape    = 2 * unicodeEscape
	// quotedRuneMax is the longest the encoder writes one rune: \u001f.
	quotedRuneMax = unicodeEscape
)

// stringSpecials sets the top bit of each byte of w, eight bytes of a string
// read little-endian, that ends a run of plain text: '"', '\\' or a byte below
// 0x20. A bit above the lowest set can be set for a plain byte, after a borrow;
// the lowest is the first byte that is not plain.
func stringSpecials(w uint64) uint64 {
	quote := w ^ (wordOnes * '"')
	slash := w ^ (wordOnes * '\\')

	return (((quote - wordOnes) &^ quote) | ((slash - wordOnes) &^ slash) | ((w - wordOnes*' ') &^ w)) & wordHighs
}

// plainByte reports whether c stands for itself in a json string.
func plainByte(c byte) bool {
	return c >= ' ' && c != '"' && c != '\\'
}

// plainTail returns the offset of the first byte of s from i that is not
// plain, read a byte at a time: the tail of a string shorter than a word,
// and nothing after the word loop stopped at a special byte.
func plainTail(s []byte, i int) int {
	for i < len(s) && plainByte(s[i]) {
		i++
	}

	return i
}

// scanString reads the json string that opens at s[start], a '"', and reports
// false when it is not a valid json string of valid UTF-8. It reads the plain
// text a word at a time, and an escape, and those that follow it at once, in
// line, so a string dense with escapes costs no call per escape.
func scanString(s []byte, start int) (quotedString, bool) {
	var q quotedString

	// less is how many bytes the escapes are longer than their text, and more
	// how many the encoder's escapes of that text are.
	less, more := 0, 0
	i := start + 1

	for {
		if i < len(s) && s[i] != '\\' {
			for len(s)-i >= wordBytes {
				m := stringSpecials(binary.LittleEndian.Uint64(s[i:]))
				if m != 0 {
					i += bits.TrailingZeros64(m) / byteBits

					break
				}

				i += wordBytes
			}

			i = plainTail(s, i)
			if i < len(s) && s[i] == '"' {
				return q.closed(s[start+1:i], i+1, less, more)
			}
		}

		// What is left is a backslash, a byte below 0x20 or the end.
		if i+1 >= len(s) || s[i] != '\\' {
			return q, false
		}

		q.escaped = true

		// An escape the encoder writes as it is.
		if namedEscapes[s[i+1]] {
			less++
			more++
			i += len(`\n`)

			continue
		}

		// A rune above 0x7f outside the surrogates, which a client that
		// escapes all non-ASCII text writes most, the encoder writes as its
		// UTF-8.
		if s[i+1] == 'u' && len(s)-i >= unicodeEscape {
			if r := hex4(s[i+2 : i+unicodeEscape]); bmpRune(r) {
				less += unicodeEscape - bmpLen(r)
				q.requote = true
				i += unicodeEscape

				continue
			}
		}

		e := otherEscape(s[i:])
		if e.n == 0 {
			return q, false
		}

		less += e.less
		more += e.more
		q.requote = q.requote || e.requote
		i += e.n
	}
}

// namedEscapes are the bytes after a backslash of the escapes the encoder
// writes by name: \" \\ \b \f \n \r \t.
var namedEscapes = func() (t [256]bool) {
	for _, c := range []byte(`"\bfnrt`) {
		t[c] = true
	}

	return t
}()

// escapeSize is what an escape adds to the sizes scanString counts: n, its
// length, 0 for one json does not take; less, how many bytes it is longer
// than its text; more, how many the encoder's escape of that text is; and
// requote, whether the encoder writes the text another way.
type escapeSize struct {
	n, less, more int
	requote       bool
}

// otherEscape sizes the escape that opens esc, a backslash and at least one
// byte after it, that is not one scanString reads in line: \/, or a \u escape
// of a rune below 0x80 or of a surrogate pair.
func otherEscape(esc []byte) escapeSize {
	switch esc[1] {
	case '/':
		return escapeSize{n: len(`\/`), less: 1, requote: true}
	case 'u':
		r, n, canonical := readUnicodeEscape(esc)
		if n == 0 {
			return escapeSize{}
		}

		text := utf8.RuneLen(r)

		return escapeSize{n: n, less: n - text, more: quotedRuneLen(r) - text, requote: !canonical}
	default:
		return escapeSize{}
	}
}

// bmpRune reports whether r, the rune of a \uXXXX escape or -1, is above 0x7f
// and not a surrogate: one the encoder writes as its UTF-8, of bmpLen bytes.
func bmpRune(r rune) bool {
	return r >= utf8.RuneSelf && !utf16.IsSurrogate(r)
}

// bmpLen is the length of the UTF-8 of r, a rune bmpRune takes.
func bmpLen(r rune) int {
	const (
		twoByteMax = 0x7ff
		twoBytes   = 2
		threeBytes = 3
	)

	if r <= twoByteMax {
		return twoBytes
	}

	return threeBytes
}

// appendBMP appends the UTF-8 of r, a rune bmpRune takes.
func appendBMP(dst []byte, r rune) []byte {
	const (
		twoByteMax = 0x7ff
		lead2      = 0xc0
		lead3      = 0xe0
		cont       = 0x80
		contBits   = 6
		leadShift  = 2 * contBits
		contMask   = 0x3f
	)

	// r is at most 0xffff, so every shift below leaves a value of one byte.
	lo, mid, hi := byte(r&contMask), byte(r>>contBits&contMask), byte(r>>leadShift&contMask)

	if r <= twoByteMax {
		return append(dst, lead2|mid, cont|lo)
	}

	return append(dst, lead3|hi, cont|mid, cont|lo)
}

// readUnicodeEscape reads the \uXXXX escape that opens esc, with the one after
// it for a surrogate pair, and returns its rune and its length, 0 when it is
// not one json takes: a surrogate not in a pair. canonical reports whether the
// encoder writes the rune so (controlEscape).
func readUnicodeEscape(esc []byte) (r rune, n int, canonical bool) {
	if len(esc) < unicodeEscape {
		return 0, 0, false
	}

	r = hex4(esc[2:unicodeEscape])

	switch {
	case r < 0:
		return 0, 0, false
	case utf16.IsSurrogate(r):
		if len(esc) < pairEscape || esc[unicodeEscape] != '\\' || esc[unicodeEscape+1] != 'u' {
			return 0, 0, false
		}

		pair := utf16.DecodeRune(r, hex4(esc[unicodeEscape+2:pairEscape]))
		if pair == utf8.RuneError {
			return 0, 0, false
		}

		return pair, pairEscape, false
	default:
		return r, unicodeEscape, r < ' ' && controlEscape(esc[2:unicodeEscape])
	}
}

// hexValues are the values of the hex digits, and noHex every other byte.
var hexValues = func() (t [256]byte) {
	for c := range t {
		t[c] = noHex
	}

	for v, c := range []byte(lowerHex) {
		t[c] = byte(v)
	}

	for v, c := range []byte("ABCDEF") {
		t[c] = byte(v + len("0123456789"))
	}

	return t
}()

const noHex = 0xff

// hex4 is the value of four hex digits, in either case, or -1.
func hex4(h []byte) rune {
	const maxDigit = 0xf

	a, b, c, d := hexValues[h[0]], hexValues[h[1]], hexValues[h[2]], hexValues[h[3]]
	if (a | b | c | d) > maxDigit {
		return -1
	}

	return rune(a)<<12 | rune(b)<<8 | rune(c)<<4 | rune(d)
}

// quotedRuneLen is the length of r as the encoder writes it in a string.
func quotedRuneLen(r rune) int {
	switch {
	case r == '"' || r == '\\':
		return len(`\n`)
	case r < ' ':
		if namedControl(r) != 0 {
			return len(`\n`)
		}

		return unicodeEscape
	default:
		return utf8.RuneLen(r)
	}
}

// namedControl is the letter the encoder escapes r with, or 0 for a rune it
// writes another way.
func namedControl(r rune) byte {
	switch r {
	case '\b':
		return 'b'
	case '\f':
		return 'f'
	case '\n':
		return 'n'
	case '\r':
		return 'r'
	case '\t':
		return 't'
	default:
		return 0
	}
}

// appendQuotedRune appends r as the encoder writes it in a string.
func appendQuotedRune(dst []byte, r rune) []byte {
	switch {
	case r == '"' || r == '\\':
		return append(dst, '\\', byte(r))
	case r < ' ':
		if c := namedControl(r); c != 0 {
			return append(dst, '\\', c)
		}

		return append(dst, '\\', 'u', '0', '0', lowerHex[r>>4], lowerHex[r&0xf])
	default:
		return utf8.AppendRune(dst, r)
	}
}

// appendEscape appends the text of the escape that opens esc, which
// scanString took, as the encoder writes it, and returns the escape's length.
func appendEscape(dst, esc []byte) ([]byte, int) {
	switch esc[1] {
	case 'u':
		r, n, _ := readUnicodeEscape(esc)

		return appendQuotedRune(dst, r), n
	case '/':
		return append(dst, '/'), len(`\/`)
	default:
		return append(dst, esc[0], esc[1]), len(`\n`)
	}
}

// appendCanonical appends quoted, a json string scanString took, as the
// encoder quotes its text.
func appendCanonical(dst, quoted []byte) []byte {
	for len(quoted) > 0 {
		if quoted[0] == '\\' {
			var n int

			dst, n = appendEscape(dst, quoted)
			quoted = quoted[n:]

			continue
		}

		run := bytes.IndexByte(quoted, '\\')
		if run < 0 {
			run = len(quoted)
		}

		dst = append(dst, quoted[:run]...)
		quoted = quoted[run:]
	}

	return dst
}

// canonChunk is the room writeCanonical writes escapes into before it writes
// them out.
const canonChunk = 512

// writeCanonical writes quoted, a json string scanString took, to out as the
// encoder quotes its text. Escapes are written into a buffer on the stack, and
// it into out when full, so dense escapes cost no call to out each.
func writeCanonical(out *strings.Builder, quoted []byte) {
	var chunk [canonChunk]byte

	b := chunk[:0]

	for len(quoted) > 0 {
		if quoted[0] != '\\' {
			run := bytes.IndexByte(quoted, '\\')
			if run < 0 {
				run = len(quoted)
			}

			if run > cap(b)-len(b) {
				out.Write(b)
				out.Write(quoted[:run])
				b = b[:0]
			} else {
				b = append(b, quoted[:run]...)
			}

			quoted = quoted[run:]

			continue
		}

		if cap(b)-len(b) < quotedRuneMax {
			out.Write(b)
			b = b[:0]
		}

		if quoted[1] == 'u' {
			if r := hex4(quoted[2:unicodeEscape]); bmpRune(r) {
				b = appendBMP(b, r)
				quoted = quoted[unicodeEscape:]

				continue
			}
		}

		var n int

		b, n = appendEscape(b, quoted)
		quoted = quoted[n:]
	}

	out.Write(b)
}

// quotedAt reads the json string at i, and notes it in quoted and requoted.
func (sc *jsonScan) quotedAt() (quotedString, bool) {
	sc.skipSpace()

	start := sc.i
	if start >= len(sc.s) || sc.s[start] != '"' {
		return quotedString{}, false
	}

	q, ok := scanString(sc.s, start)
	if !ok {
		return q, false
	}

	sc.i = q.end
	sc.quoted, sc.requoted = sc.s[start:q.end], q.requote

	return q, true
}

// quotedView is the last string read, quoted as the encoder quotes its text,
// for comparing: a view of s, or for a string quoted again a view of k.canon,
// which only grows during a scan, so its earlier views hold.
func (sc *jsonScan) quotedView() []byte {
	if !sc.requoted {
		return sc.quoted
	}

	from := len(sc.k.canon)
	sc.k.canon = appendCanonical(sc.k.canon, sc.quoted)

	return sc.k.canon[from:]
}

// str reads a string and returns the length of its text. A string whose
// escapes are each as the encoder writes it ('"' and '\\' by name, each byte
// below 0x20 by name when it has one, \b \f \n \r \t, and as \u00xx in lower
// case otherwise, and nothing else escaped) is read in place. A request's
// string escaped another way is noted to be quoted again; any other is
// refused.
func (sc *jsonScan) str() (int, bool) {
	q, ok := sc.quotedAt()
	if !ok {
		return 0, false
	}

	if q.requote {
		if !sc.request {
			return 0, false
		}

		start := q.end - len(sc.quoted)
		sc.k.edits = append(sc.k.edits, jsonEdit{start: start, end: q.end, requote: true})
		sc.shrink += q.end - start - q.canon
	}

	return q.text, true
}

// lowerHex are the digits of a \u escape the encoder writes, in order.
const lowerHex = "0123456789abcdef"

// controlEscape reports whether hex, the four digits of a \u escape, are
// those the encoder writes: a byte below 0x20 that has no name, in lower case.
func controlEscape(hex []byte) bool {
	if hex[0] != '0' || hex[1] != '0' || (hex[2] != '0' && hex[2] != '1') {
		return false
	}

	low := hexValues[hex[3]]
	if low == noHex || hex[3] < '0' || (hex[3] > '9' && hex[3] < 'a') {
		return false
	}

	return namedControl(rune(hex[2]-'0')<<4|rune(low)) == 0
}

// number reads a number in canonical form, and returns its size.
func (sc *jsonScan) number() (int, bool) {
	q, ok := sc.quotedAt()
	if !ok || q.escaped {
		return 0, false
	}

	text := sc.quoted[1 : len(sc.quoted)-1]

	// Text String could not have written is refused before it is parsed, so
	// a number written another way, 1.0 say, costs no allocation to refuse.
	if !canonicalShape(text) {
		return 0, false
	}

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
	q, ok := sc.quotedAt()
	if !ok || q.escaped {
		return 0, false
	}

	text := sc.quoted[1 : len(sc.quoted)-1]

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
		n, ok := one()
		if !ok {
			return 0, false
		}

		k.set = append(k.set, sc.quotedView())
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
