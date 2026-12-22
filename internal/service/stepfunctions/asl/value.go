package asl

import (
	"strings"

	"github.com/kylecannon/gostack/internal/pyjson"
)

// A value of a running state machine is what Python's json module reads into:
// nil, bool, string, int64 for a number written without a fraction or an
// exponent, float64 for any other number, []any and *Object. Numbers keep the
// int and float kinds apart because the history prints 1 and 1.0 differently.

// Object is a JSON object that keeps its members in the order they were first
// set, as a Python dict does.
type Object = pyjson.Object

// NewObject returns an empty object.
func NewObject() *Object { return pyjson.NewObject() }

// Copy is a deep copy of v.
func Copy(v any) any { return pyjson.Copy(v) }

func clone(v any) any { return pyjson.Copy(v) }

// ParseJSON reads one JSON document into a value.
func ParseJSON(text string) (any, error) {
	return pyjson.Parse(text) //nolint:wrapcheck // the error is the cause as it is.
}

func parseNumber(text string) any { return pyjson.ParseNumber(text) }

// Compact is v as Python's json.dumps writes it with separators (",", ":").
func Compact(v any) string { return pyjson.Compact(v) }

// Spaced is v as Python's json.dumps writes it with its default separators.
func Spaced(v any) string { return pyjson.Spaced(v) }

func pyFloat(f float64) string { return pyjson.Float(f) }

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
		parts := make([]string, t.Len())
		for i, k := range t.Keys() {
			parts[i] = pyRepr(k) + ": " + pyRepr(t.Value(k))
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

		for _, k := range at.Keys() {
			bv, ok := bt.Get(k)
			if !ok || !pyEqual(at.Value(k), bv) {
				return false
			}
		}

		return true
	}

	return false
}

// boolNumbers are the numbers Python's bool is equal to.
var boolNumbers = map[bool]int64{false: 0, true: 1}
