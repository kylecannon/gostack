package asl

import (
	"math"

	"github.com/kylecannon/gostack/internal/jsonata"
)

// toQuery is v as the JSONata engine holds values: every number a float64,
// null apart from undefined. It shares nothing with v that can change.
func toQuery(v any) any {
	switch t := v.(type) {
	case nil:
		return jsonata.Null{}
	case int64:
		return float64(t)
	case int:
		return float64(t)
	case []any:
		items := make([]any, len(t))
		for i := range t {
			items[i] = toQuery(t[i])
		}

		return jsonata.NewArray(items...)
	case *Object:
		o := jsonata.NewObject()
		for _, k := range t.Keys() {
			o.Set(k, toQuery(t.Value(k)))
		}

		return o
	default:
		return v
	}
}

// maxExact is the largest float64 below which every whole number has a
// float64 of its own.
const maxExact = 1 << 53

// fromQuery is the result v of an expression as a value of the execution. A
// whole number comes back as an integer, whatever it was computed from, so it
// prints without a fraction. ok is false when v is or holds a function, which
// JSON has no form for.
func fromQuery(v any) (out any, ok bool) {
	switch t := v.(type) {
	case nil, jsonata.Null:
		return nil, true
	case bool, string:
		return t, true
	case float64:
		if t == math.Trunc(t) && math.Abs(t) <= maxExact {
			return int64(t), true
		}

		return t, true
	case *jsonata.Array:
		items := make([]any, len(t.Items))
		for i := range t.Items {
			items[i], ok = fromQuery(t.Items[i])
			if !ok {
				return nil, false
			}
		}

		return items, true
	case *jsonata.Object:
		o := NewObject()

		for _, k := range t.Keys() {
			member, _ := t.Get(k)

			x, ok := fromQuery(member)
			if !ok {
				return nil, false
			}

			o.Set(k, x)
		}

		return o, true
	default:
		return nil, false
	}
}
