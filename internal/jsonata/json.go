package jsonata

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// DecodeJSON reads one JSON value into the package's value model, keeping
// object key order. A lone surrogate escape such as \ud800 is kept, as its
// three-byte WTF-8 form, since a JavaScript string can hold one.
func DecodeJSON(data []byte) (any, error) {
	return decodeTicked(data, nil)
}

// decodeTicked is DecodeJSON ticking st for each value it reads, for
// $clone.
func decodeTicked(data []byte, st *evalState) (any, error) {
	err := st.work(len(data) >> 12)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) {
		return nil, errors.New("decode json: invalid UTF-8")
	}
	d := &jsonDecoder{data: data, st: st}
	d.space()
	v, err := d.value(0)
	if err != nil {
		return nil, err
	}
	d.space()
	if d.pos != len(d.data) {
		return nil, d.fail("data after the value")
	}
	return v, nil
}

// maxJSONDepth bounds nesting so that hostile input cannot exhaust the stack.
const maxJSONDepth = 10000

type jsonDecoder struct {
	data []byte
	pos  int
	st   *evalState
}

func (d *jsonDecoder) fail(msg string) error {
	return fmt.Errorf("decode json: %s at offset %d", msg, d.pos)
}

func (d *jsonDecoder) space() {
	for d.pos < len(d.data) {
		switch d.data[d.pos] {
		case ' ', '\t', '\n', '\r':
			d.pos++
		default:
			return
		}
	}
}

func (d *jsonDecoder) literal(word string, v any) (any, error) {
	if !bytes.HasPrefix(d.data[d.pos:], []byte(word)) {
		return nil, d.fail("invalid literal")
	}
	d.pos += len(word)
	return v, nil
}

func (d *jsonDecoder) value(depth int) (any, error) {
	if depth > maxJSONDepth {
		return nil, d.fail("nesting too deep")
	}
	if d.pos >= len(d.data) {
		return nil, d.fail("unexpected end")
	}
	switch c := d.data[d.pos]; {
	case c == '{':
		return d.object(depth)
	case c == '[':
		return d.array(depth)
	case c == '"':
		return d.string()
	case c == 't':
		return d.literal("true", true)
	case c == 'f':
		return d.literal("false", false)
	case c == 'n':
		return d.literal("null", Null{})
	case c == '-' || c >= '0' && c <= '9':
		return d.number()
	}
	return nil, d.fail("unexpected character")
}

func (d *jsonDecoder) object(depth int) (any, error) {
	d.pos++
	obj := NewObject()
	d.space()
	if d.pos < len(d.data) && d.data[d.pos] == '}' {
		d.pos++
		return obj, nil
	}
	for {
		d.space()
		if d.pos >= len(d.data) || d.data[d.pos] != '"' {
			return nil, d.fail("expected a key")
		}
		key, err := d.string()
		if err != nil {
			return nil, err
		}
		d.space()
		if d.pos >= len(d.data) || d.data[d.pos] != ':' {
			return nil, d.fail("expected ':'")
		}
		d.pos++
		d.space()
		v, err := d.value(depth + 1)
		if err != nil {
			return nil, err
		}
		name, _ := key.(string)
		err = d.st.tick()
		if err != nil {
			return nil, err
		}
		obj.Set(name, v)
		d.space()
		if d.pos >= len(d.data) {
			return nil, d.fail("unexpected end")
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
		case '}':
			d.pos++
			return obj, nil
		default:
			return nil, d.fail("expected ',' or '}'")
		}
	}
}

func (d *jsonDecoder) array(depth int) (any, error) {
	d.pos++
	arr := &Array{Items: []any{}}
	d.space()
	if d.pos < len(d.data) && d.data[d.pos] == ']' {
		d.pos++
		return arr, nil
	}
	for {
		d.space()
		v, err := d.value(depth + 1)
		if err == nil {
			err = d.st.tick()
		}
		if err != nil {
			return nil, err
		}
		arr.Items = append(arr.Items, v)
		d.space()
		if d.pos >= len(d.data) {
			return nil, d.fail("unexpected end")
		}
		switch d.data[d.pos] {
		case ',':
			d.pos++
		case ']':
			d.pos++
			return arr, nil
		default:
			return nil, d.fail("expected ',' or ']'")
		}
	}
}

func (d *jsonDecoder) number() (any, error) {
	start := d.pos
	if d.data[d.pos] == '-' {
		d.pos++
	}
	digits := func() int {
		n := 0
		for d.pos < len(d.data) && d.data[d.pos] >= '0' && d.data[d.pos] <= '9' {
			d.pos++
			n++
		}
		return n
	}
	intStart := d.pos
	if n := digits(); n == 0 || n > 1 && d.data[intStart] == '0' {
		return nil, d.fail("invalid number")
	}
	if d.pos < len(d.data) && d.data[d.pos] == '.' {
		d.pos++
		if digits() == 0 {
			return nil, d.fail("invalid number")
		}
	}
	if d.pos < len(d.data) && (d.data[d.pos] == 'e' || d.data[d.pos] == 'E') {
		d.pos++
		if d.pos < len(d.data) && (d.data[d.pos] == '+' || d.data[d.pos] == '-') {
			d.pos++
		}
		if digits() == 0 {
			return nil, d.fail("invalid number")
		}
	}
	f, err := strconv.ParseFloat(string(d.data[start:d.pos]), 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return nil, d.fail("invalid number")
	}
	return f, nil
}

func (d *jsonDecoder) hex4() (uint16, error) {
	if d.pos+4 > len(d.data) || !isHex(string(d.data[d.pos:d.pos+4])) {
		return 0, d.fail("invalid \\u escape")
	}
	v, _ := strconv.ParseUint(string(d.data[d.pos:d.pos+4]), 16, 16)
	d.pos += 4
	return uint16(v), nil
}

func (d *jsonDecoder) string() (any, error) {
	d.pos++
	start := d.pos
	for d.pos < len(d.data) && d.data[d.pos] != '"' && d.data[d.pos] != '\\' && d.data[d.pos] >= 0x20 {
		d.pos++
	}
	if d.pos < len(d.data) && d.data[d.pos] == '"' {
		s := string(d.data[start:d.pos])
		d.pos++
		return s, nil
	}
	var b strings.Builder
	b.Write(d.data[start:d.pos])
	var units []uint16
	flush := func() {
		if units != nil {
			b.WriteString(decodeUTF16(units))
			units = nil
		}
	}
	for {
		if d.pos >= len(d.data) {
			return nil, d.fail("unterminated string")
		}
		c := d.data[d.pos]
		switch {
		case c == '"':
			d.pos++
			flush()
			return b.String(), nil
		case c < 0x20:
			return nil, d.fail("control character in string")
		case c == '\\':
			d.pos++
			if d.pos >= len(d.data) {
				return nil, d.fail("unterminated string")
			}
			e := d.data[d.pos]
			d.pos++
			if e == 'u' {
				u, err := d.hex4()
				if err != nil {
					return nil, err
				}
				units = append(units, u)
				continue
			}
			flush()
			switch e {
			case '"', '\\', '/':
				b.WriteByte(e)
			case 'b':
				b.WriteByte('\b')
			case 'f':
				b.WriteByte('\f')
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			default:
				return nil, d.fail("invalid escape")
			}
		default:
			flush()
			b.WriteByte(c)
			d.pos++
		}
	}
}

// FromGo converts a value built from Go maps, slices and scalars, such as
// the output of encoding/json, into the package's value model. Map keys come
// out sorted, since a Go map has no order.
func FromGo(v any) any {
	switch t := v.(type) {
	case nil:
		return Null{}
	case int:
		return float64(t)
	case int8:
		return float64(t)
	case int16:
		return float64(t)
	case int32:
		return float64(t)
	case int64:
		return float64(t)
	case uint:
		return float64(t)
	case uint8:
		return float64(t)
	case uint16:
		return float64(t)
	case uint32:
		return float64(t)
	case uint64:
		return float64(t)
	case float32:
		return float64(t)
	case json.Number:
		f, _ := t.Float64()
		return f
	case []any:
		arr := &Array{Items: make([]any, len(t))}
		for i, it := range t {
			arr.Items[i] = FromGo(it)
		}
		return arr
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		obj := newObjectCap(len(t))
		for _, k := range keys {
			obj.Set(k, FromGo(t[k]))
		}
		return obj
	}
	return v
}

// ToGo converts a result into plain Go values: map[string]any, []any,
// float64, string, bool and nil for both null and undefined. Functions
// become nil.
func ToGo(v any) any {
	switch t := v.(type) {
	case Null:
		return nil
	case *Array:
		out := make([]any, len(t.Items))
		for i, it := range t.Items {
			out[i] = ToGo(it)
		}
		return out
	case *Object:
		out := make(map[string]any, t.Len())
		for _, k := range t.keys {
			out[k] = ToGo(t.vals[k])
		}
		return out
	case float64, string, bool:
		return t
	}
	return nil
}

// stringify is JSON.stringify(value, replacer, indent) with $string's
// replacer: numbers that are not integers go through toPrecision(15), and
// functions become "". A non-finite number nested in the value fails D1001.
// Output past limit bytes fails D2017, which also bounds the time spent on a
// value that shares its parts many times over.
func stringify(v any, limit int) (string, error) {
	return stringifyIn(nil, v, false, limit)
}

// stringifyIn is stringify in an evaluation, for $string, which can also
// indent: it ticks st for each value it writes, and for each 4 KiB of a
// string.
func stringifyIn(st *evalState, v any, pretty bool, limit int) (string, error) {
	var b strings.Builder
	err := writeJSON(&b, st, v, pretty, 0, limit)
	if err != nil {
		return "", err
	}
	return b.String(), nil
}

func writeJSON(b *strings.Builder, st *evalState, v any, pretty bool, depth, limit int) error {
	if b.Len() > limit {
		return &Error{Code: "D2017", Value: float64(limit)}
	}
	err := st.tick()
	if err != nil {
		return err
	}
	switch t := v.(type) {
	case nil, Null:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case float64:
		if math.IsInf(t, 0) {
			return &Error{Code: "D1001", Value: t}
		}
		if math.IsNaN(t) {
			b.WriteString("null")
			return nil
		}
		if !isInteger(t) {
			t = toPrecision15(t)
		}
		b.WriteString(formatJSNumber(t))
	case string:
		if b.Len()+len(t) > limit {
			return &Error{Code: "D2017", Value: float64(limit)}
		}
		err = st.work(len(t) >> 12)
		if err != nil {
			return err
		}
		writeJSONString(b, t)
	case *lambda, *native, *goFunc:
		b.WriteString(`""`)
	case *Array:
		if len(t.Items) == 0 {
			b.WriteString("[]")
			return nil
		}
		if depth >= maxValueDepth {
			return depthError()
		}
		b.WriteByte('[')
		for i, it := range t.Items {
			if i > 0 {
				b.WriteByte(',')
			}
			newline(b, pretty, depth+1)
			err := writeJSON(b, st, it, pretty, depth+1, limit)
			if err != nil {
				return err
			}
		}
		newline(b, pretty, depth)
		b.WriteByte(']')
	case *Object:
		if depth >= maxValueDepth {
			return depthError()
		}
		first := true
		b.WriteByte('{')
		for _, k := range t.keys {
			val := t.vals[k]
			if val == nil {
				continue
			}
			if !first {
				b.WriteByte(',')
			}
			first = false
			newline(b, pretty, depth+1)
			writeJSONString(b, k)
			b.WriteByte(':')
			if pretty {
				b.WriteByte(' ')
			}
			err := writeJSON(b, st, val, pretty, depth+1, limit)
			if err != nil {
				return err
			}
		}
		if !first {
			newline(b, pretty, depth)
		}
		b.WriteByte('}')
	case tuple:
		obj := NewObject()
		for k, val := range t {
			obj.Set(k, val)
		}
		return writeJSON(b, st, obj, pretty, depth, limit)
	default:
		b.WriteString("{}")
	}
	return nil
}

func newline(b *strings.Builder, pretty bool, depth int) {
	if !pretty {
		return
	}
	b.WriteByte('\n')
	for range depth {
		b.WriteString("  ")
	}
}

// writeJSONString writes s quoted as JSON.stringify does: only the quote,
// the backslash and control characters are escaped.
func writeJSONString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch c {
			case '"':
				b.WriteString(`\"`)
			case '\\':
				b.WriteString(`\\`)
			case '\b':
				b.WriteString(`\b`)
			case '\f':
				b.WriteString(`\f`)
			case '\n':
				b.WriteString(`\n`)
			case '\r':
				b.WriteString(`\r`)
			case '\t':
				b.WriteString(`\t`)
			default:
				if c < 0x20 {
					fmt.Fprintf(b, `\u%04x`, c)
				} else {
					b.WriteByte(c)
				}
			}
			i++
			continue
		}
		if isSurrogateAt(s, i) {
			fmt.Fprintf(b, `\u%04x`, rune(s[i]&0x0F)<<12|rune(s[i+1]&0x3F)<<6|rune(s[i+2]&0x3F))
			i += 3
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteString("�")
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	b.WriteByte('"')
}

// utf16Len is the length of s in UTF-16 code units, JavaScript's
// String.prototype.length.
func utf16Len(s string) int {
	n := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			n++
			i++
			continue
		}
		if isSurrogateAt(s, i) {
			n++
			i += 3
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		n += utf16.RuneLen(r)
		i += size
	}
	return n
}

// isSurrogateAt reports whether s holds a WTF-8 encoded surrogate at i.
func isSurrogateAt(s string, i int) bool {
	return i+2 < len(s) && s[i] == 0xED && s[i+1] >= 0xA0 && s[i+1] <= 0xBF
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}
