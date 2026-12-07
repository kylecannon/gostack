package asl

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

// A value of a running state machine is what Python's json module reads into:
// nil, bool, string, int64 for a number written without a fraction or an
// exponent, float64 for any other number, []any and *Object. Numbers keep the
// int and float kinds apart because the history prints 1 and 1.0 differently.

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

// obj builds an object from name and value pairs, for the values this package
// makes itself.
func obj(pairs ...any) *Object {
	o := NewObject()
	for i := 0; i+1 < len(pairs); i += 2 {
		name, _ := pairs[i].(string)
		o.Set(name, pairs[i+1])
	}

	return o
}

// Copy is a deep copy of v.
func Copy(v any) any { return clone(v) }

func clone(v any) any {
	switch t := v.(type) {
	case *Object:
		c := &Object{keys: make([]string, len(t.keys)), vals: make(map[string]any, len(t.vals))}
		copy(c.keys, t.keys)

		for k, x := range t.vals {
			c.vals[k] = clone(x)
		}

		return c
	case []any:
		c := make([]any, len(t))
		for i := range t {
			c[i] = clone(t[i])
		}

		return c
	default:
		return v
	}
}

// errTrailing is the error for a document with more after its value.
var errTrailing = errors.New("extra data after the JSON value")

// maxDepth bounds the nesting a document may have, as Python's recursion limit
// does.
const maxDepth = 900

// ParseJSON reads one JSON document into a value.
func ParseJSON(text string) (any, error) {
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
	if depth > maxDepth {
		return nil, errors.New("the JSON value is nested too deeply")
	}

	tok, err := dec.ReadToken()
	if err != nil {
		return nil, fmt.Errorf("read JSON: %w", err)
	}

	switch tok.Kind() {
	case 'n':
		return jsonNull, nil
	case 't', 'f':
		return tok.Bool(), nil
	case '"':
		return tok.String(), nil
	case '0':
		return parseNumber(tok.String()), nil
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

// parseNumber reads a JSON number as Python does: an int when it has no
// fraction or exponent, a float otherwise. An int too large for int64 is a
// float.
func parseNumber(text string) any {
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
		b.WriteString(pyFloat(t))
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

// spacedLen is the length of Spaced(v) for compact, which is Compact(v): one
// byte more for each comma and colon outside a string.
func spacedLen(compact string) int {
	n := len(compact)
	inString := false

	for i := 0; i < len(compact); i++ {
		switch c := compact[i]; {
		case inString && c == '\\':
			i++
		case c == '"':
			inString = !inString
		case !inString && (c == ',' || c == ':'):
			n++
		default:
		}
	}

	return n
}

// pyFloat is Python's repr of f: the shortest digits that read back as f, in
// positional form for a decimal exponent from -4 to 15 and in exponent form
// otherwise.
func pyFloat(f float64) string {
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

// pyStr is str(v) as Python prints a value in an f-string: a string as it is,
// anything else as its repr.
func pyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}

	return pyRepr(v)
}

// pyRepr is Python's repr of a JSON value.
func pyRepr(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case bool:
		if t {
			return "True"
		}

		return "False"
	case string:
		if strings.Contains(t, "'") && !strings.Contains(t, `"`) {
			return `"` + t + `"`
		}

		return "'" + strings.ReplaceAll(strings.ReplaceAll(t, `\`, `\\`), "'", `\'`) + "'"
	case []any:
		parts := make([]string, len(t))
		for i := range t {
			parts[i] = pyRepr(t[i])
		}

		return "[" + strings.Join(parts, ", ") + "]"
	case *Object:
		parts := make([]string, len(t.keys))
		for i, k := range t.keys {
			parts[i] = pyRepr(k) + ": " + pyRepr(t.vals[k])
		}

		return "{" + strings.Join(parts, ", ") + "}"
	default:
		return Spaced(v)
	}
}

// typeName is the JSON type of v as AWS's messages name it.
func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case int64, float64, int:
		return "number"
	case []any:
		return "array"
	default:
		return "object"
	}
}

// pyTypeName is Python's type(v) as an f-string prints it.
func pyTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "<class 'NoneType'>"
	case bool:
		return "<class 'bool'>"
	case string:
		return "<class 'str'>"
	case int64, int:
		return "<class 'int'>"
	case float64:
		return "<class 'float'>"
	case []any:
		return "<class 'list'>"
	default:
		return "<class 'dict'>"
	}
}

// toFloat is the number v as a float64, and whether v is a number. A bool is
// not a number here.
func toFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case int64:
		return float64(t), true
	case int:
		return float64(t), true
	case float64:
		return t, true
	}

	return 0, false
}

// Equal is Python's == between two JSON values, as StartExecution compares
// the input of a running execution with a repeated request's.
func Equal(a, b any) bool { return pyEqual(a, b) }

// pyEqual is Python's == between two JSON values: numbers compare by value
// whatever their kind, and a bool equals the number 1 or 0.
func pyEqual(a, b any) bool {
	if ab, ok := a.(bool); ok {
		if bb, ok := b.(bool); ok {
			return ab == bb
		}

		a = boolNumbers[ab]
	}

	if bb, ok := b.(bool); ok {
		b = boolNumbers[bb]
	}

	if af, ok := toFloat(a); ok {
		bf, ok := toFloat(b)

		return ok && af == bf
	}

	switch at := a.(type) {
	case nil:
		return b == nil
	case string:
		bs, ok := b.(string)

		return ok && at == bs
	case []any:
		bt, ok := b.([]any)
		if !ok || len(at) != len(bt) {
			return false
		}

		for i := range at {
			if !pyEqual(at[i], bt[i]) {
				return false
			}
		}

		return true
	case *Object:
		bt, ok := b.(*Object)
		if !ok || at.Len() != bt.Len() {
			return false
		}

		for _, k := range at.keys {
			bv, ok := bt.vals[k]
			if !ok || !pyEqual(at.vals[k], bv) {
				return false
			}
		}

		return true
	}

	return false
}

// maxBMP is the last rune of the Basic Multilingual Plane: a rune past it is
// written as a UTF-16 surrogate pair.
const maxBMP = 0xffff

// boolNumbers are the numbers Python's bool is equal to.
var boolNumbers = map[bool]int64{false: 0, true: 1}
