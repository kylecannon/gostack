// Package pyjson holds JSON values as Python's json module reads and writes
// them, which is how boto3 and LocalStack see a request or an answer: nil,
// bool, string, int64 for a number written without a fraction or an
// exponent, float64 for any other number, []any and *Object. Numbers keep the
// int and float kinds apart because Python prints 1 and 1.0 differently, and
// an Object keeps its members in the order they were first set, as a dict
// does.
package pyjson

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Object is a JSON object that keeps its members in the order they were first
// set, as a Python dict does.
type Object struct {
	keys []string
	vals map[string]any
}

// NewObject returns an empty object.
func NewObject() *Object {
	return &Object{vals: map[string]any{}}
}

// Len is the number of members.
func (o *Object) Len() int { return len(o.keys) }

// Keys are the member names in order. The caller does not change the slice.
func (o *Object) Keys() []string { return o.keys }

// Get returns the member name and whether it is there.
func (o *Object) Get(name string) (any, bool) {
	v, ok := o.vals[name]

	return v, ok
}

// Value is the member name, nil when it is not there.
func (o *Object) Value(name string) any { return o.vals[name] }

// Set sets the member name, in place when it is there already.
func (o *Object) Set(name string, v any) {
	if _, ok := o.vals[name]; !ok {
		o.keys = append(o.keys, name)
	}

	o.vals[name] = v
}

// Delete removes the member name.
func (o *Object) Delete(name string) {
	if _, ok := o.vals[name]; !ok {
		return
	}

	delete(o.vals, name)

	for i, k := range o.keys {
		if k == name {
			o.keys = append(o.keys[:i:i], o.keys[i+1:]...)

			break
		}
	}
}

// Copy is a deep copy of v.
func Copy(v any) any {
	switch t := v.(type) {
	case *Object:
		c := &Object{keys: make([]string, len(t.keys)), vals: make(map[string]any, len(t.vals))}
		copy(c.keys, t.keys)

		for k, x := range t.vals {
			c.vals[k] = Copy(x)
		}

		return c
	case []any:
		c := make([]any, len(t))
		for i := range t {
			c[i] = Copy(t[i])
		}

		return c
	default:
		return v
	}
}

// null is the JSON null as a value.
var null any

// errTrailing is the error for a document with more after its value.
var errTrailing = errors.New("extra data after the JSON value")

// MaxDepth is how deeply the values of a document may nest for Parse to read
// it, as Python's recursion limit bounds it.
const MaxDepth = 900

// Parse reads one JSON document into a value.
func Parse(text string) (any, error) {
	dec := jsontext.NewDecoder(strings.NewReader(text), jsontext.AllowDuplicateNames(true))

	v, err := readValue(dec, 0)
	if err != nil {
		return nil, err
	}

	_, err = dec.ReadToken()
	if !errors.Is(err, io.EOF) {
		return nil, errTrailing
	}

	return v, nil
}

func readValue(dec *jsontext.Decoder, depth int) (any, error) {
	if depth > MaxDepth {
		return nil, errors.New("the JSON value is nested too deeply")
	}

	tok, err := dec.ReadToken()
	if err != nil {
		return nil, fmt.Errorf("read JSON: %w", err)
	}

	switch tok.Kind() {
	case 'n':
		return null, nil
	case 't', 'f':
		return tok.Bool(), nil
	case '"':
		return tok.String(), nil
	case '0':
		return ParseNumber(tok.String()), nil
	case '[':
		return readArray(dec, depth)
	case '{':
		return readObject(dec, depth)
	default:
		return nil, fmt.Errorf("unexpected JSON token %v", tok.Kind())
	}
}

func readArray(dec *jsontext.Decoder, depth int) ([]any, error) {
	arr := []any{}

	for dec.PeekKind() != ']' {
		v, err := readValue(dec, depth+1)
		if err != nil {
			return nil, err
		}

		arr = append(arr, v)
	}

	_, err := dec.ReadToken()
	if err != nil {
		return nil, fmt.Errorf("read JSON: %w", err)
	}

	return arr, nil
}

func readObject(dec *jsontext.Decoder, depth int) (*Object, error) {
	o := NewObject()

	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return nil, fmt.Errorf("read JSON: %w", err)
		}

		// The token is void once the decoder reads on.
		key := name.String()

		v, err := readValue(dec, depth+1)
		if err != nil {
			return nil, err
		}

		o.Set(key, v)
	}

	_, err := dec.ReadToken()
	if err != nil {
		return nil, fmt.Errorf("read JSON: %w", err)
	}

	return o, nil
}

// ReadsBack reports whether Parse makes v again of the text Compact makes of it.
// It does of all but a float with no JSON form, a string that is not UTF-8 and a
// value nested deeper than MaxDepth.
func ReadsBack(v any) bool { return readsBackFrom(v, 0) }

// readsBackFrom is ReadsBack for a value at depth, as readValue counts it.
func readsBackFrom(v any, depth int) bool {
	if depth > MaxDepth {
		return false
	}

	switch t := v.(type) {
	case float64:
		return !math.IsInf(t, 0) && !math.IsNaN(t)
	case string:
		return utf8.ValidString(t)
	case []any:
		for _, item := range t {
			if !readsBackFrom(item, depth+1) {
				return false
			}
		}
	case *Object:
		for _, k := range t.Keys() {
			if !utf8.ValidString(k) || !readsBackFrom(t.Value(k), depth+1) {
				return false
			}
		}
	default:
	}

	return true
}

// ParseNumber reads a JSON number as Python does: an int when it has no
// fraction or exponent, a float otherwise. An int too large for int64 is a
// float.
func ParseNumber(text string) any {
	if !strings.ContainsAny(text, ".eE") {
		n, err := strconv.ParseInt(text, 10, 64)
		if err == nil {
			return n
		}
	}

	f, _ := strconv.ParseFloat(text, 64)

	return f
}

// Compact is v as Python's json.dumps writes it with separators (",", ":").
func Compact(v any) string {
	var b strings.Builder
	writeJSON(&b, v, ",", ":")

	return b.String()
}

// Spaced is v as Python's json.dumps writes it with its default separators.
func Spaced(v any) string {
	var b strings.Builder
	writeJSON(&b, v, ", ", ": ")

	return b.String()
}

func writeJSON(b *strings.Builder, v any, comma, colon string) {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		writeString(b, t)
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case int:
		b.WriteString(strconv.Itoa(t))
	case float64:
		b.WriteString(Float(t))
	case []any:
		b.WriteByte('[')

		for i, x := range t {
			if i > 0 {
				b.WriteString(comma)
			}

			writeJSON(b, x, comma, colon)
		}

		b.WriteByte(']')
	case *Object:
		b.WriteByte('{')

		for i, k := range t.keys {
			if i > 0 {
				b.WriteString(comma)
			}

			writeString(b, k)
			b.WriteString(colon)
			writeJSON(b, t.vals[k], comma, colon)
		}

		b.WriteByte('}')
	default:
		writeString(b, fmt.Sprint(t))
	}
}

// writeString writes s as a JSON string with Python's ensure_ascii: every
// character outside the printable ASCII range is escaped.
func writeString(b *strings.Builder, s string) {
	b.WriteByte('"')

	start := 0

	for i := 0; i < len(s); {
		if c := s[i]; c >= 0x20 && c < 0x7f && c != '"' && c != '\\' {
			i++

			continue
		}

		b.WriteString(s[start:i])

		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		start = i

		writeEscape(b, r)
	}

	b.WriteString(s[start:])
	b.WriteByte('"')
}

// jsonEscapes are the runes with a short escape of their own.
var jsonEscapes = map[rune]string{
	'"': `\"`, '\\': `\\`, '\n': `\n`, '\r': `\r`, '\t': `\t`, '\b': `\b`, '\f': `\f`,
}

// writeEscape writes r escaped: its short escape, or \u and its UTF-16 code
// units. Invalid UTF-8 arrives as utf8.RuneError, written as �.
func writeEscape(b *strings.Builder, r rune) {
	if e, ok := jsonEscapes[r]; ok {
		b.WriteString(e)

		return
	}

	if r > maxBMP {
		r1, r2 := utf16.EncodeRune(r)
		writeUnit(b, r1)
		writeUnit(b, r2)

		return
	}

	writeUnit(b, r)
}

// writeUnit writes the UTF-16 code unit u as \uXXXX.
func writeUnit(b *strings.Builder, u rune) {
	const hex = "0123456789abcdef"

	b.WriteString(`\u`)
	b.WriteByte(hex[u>>12&0xf])
	b.WriteByte(hex[u>>8&0xf])
	b.WriteByte(hex[u>>4&0xf])
	b.WriteByte(hex[u&0xf])
}

// Float is Python's repr of f: the shortest digits that read back as f, in
// positional form for a decimal exponent from -4 to 15 and in exponent form
// otherwise.
func Float(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case math.IsNaN(f):
		return "NaN"
	}

	e := strconv.FormatFloat(f, 'e', -1, 64)
	exp, _ := strconv.Atoi(e[strings.IndexByte(e, 'e')+1:])

	if exp < -4 || exp >= 16 {
		return e
	}

	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(s, ".") {
		s += ".0"
	}

	return s
}

// maxBMP is the last rune of the Basic Multilingual Plane: a rune past it is
// written as a UTF-16 surrogate pair.
const maxBMP = 0xffff
