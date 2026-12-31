package asl

import (
	"math"
	"strconv"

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

// maxResultBytes is the most bytes the results of one field's expressions
// come to together, written out: the engine holds a string once however often
// a result refers to it, so a small expression can stand for gigabytes of
// text. 4 MiB is the longest string the engine builds, and 16 times the
// output a state may hand on, which fails with its own error far below it.
const maxResultBytes = 4 << 20

// memberBytes is the least a member of an array or an object adds to the JSON
// text around it: one digit and a comma.
const memberBytes = 2

// What is wrong with a result, as the cause of the failure goes on.
const (
	resultUnsupported = "returned an unsupported result type."
	resultTooLarge    = queryThrew + queryMemoryLimit
)

// resultReader turns results of the engine into values of the execution,
// until they pass the bytes it has left.
type resultReader struct {
	left int
}

// take counts n bytes and reports whether they were left.
func (r *resultReader) take(n int) bool {
	r.left -= n

	return r.left >= 0
}

// read is the result v of an expression as a value of the execution. problem
// says why there is none, "" when there is: v is or holds a function, which
// JSON has no form for, or v passes the bytes r has left. A string counts each
// time v refers to it.
func (r *resultReader) read(v any) (out any, problem string) {
	switch t := v.(type) {
	case nil, jsonata.Null:
		return nil, ""
	case bool:
		return t, ""
	case float64:
		return fromNumber(t), ""
	case string:
		if !r.take(len(t)) {
			return nil, resultTooLarge
		}

		return t, ""
	case *jsonata.Array:
		return r.array(t)
	case *jsonata.Object:
		return r.object(t)
	default:
		return nil, resultUnsupported
	}
}

func (r *resultReader) array(a *jsonata.Array) (any, string) {
	if !r.take(memberBytes * len(a.Items)) {
		return nil, resultTooLarge
	}

	items := make([]any, len(a.Items))

	for i := range a.Items {
		x, problem := r.read(a.Items[i])
		if problem != "" {
			return nil, problem
		}

		items[i] = x
	}

	return items, ""
}

func (r *resultReader) object(from *jsonata.Object) (any, string) {
	o := NewObject()

	for _, k := range from.Keys() {
		if !r.take(memberBytes + len(k)) {
			return nil, resultTooLarge
		}

		member, _ := from.Get(k)

		x, problem := r.read(member)
		if problem != "" {
			return nil, problem
		}

		o.Set(k, x)
	}

	return o, ""
}

// fromNumber is n as a value of the execution. A whole number an int64 holds
// comes back as an integer, whatever it was computed from, with the digits
// JavaScript prints: the shortest that read back as n, and zeros.
func fromNumber(n float64) any {
	switch {
	case n != math.Trunc(n), n < math.MinInt64, n >= -math.MinInt64:
		return n
	case math.Abs(n) <= maxExact:
		return int64(n)
	}

	whole, err := strconv.ParseInt(strconv.FormatFloat(n, 'f', -1, 64), 10, 64)
	if err != nil {
		// Only -2^63 comes here: JavaScript's -9223372036854776000 is below it.
		return int64(n)
	}

	return whole
}
