package jsonata

import (
	"maps"
	"math"
	"slices"
	"strconv"
)

// Values an expression reads and returns:
//
//   - nil is JSONata's undefined (no value);
//   - Null is JSON null;
//   - bool, float64 and string are JSON booleans, numbers and strings;
//   - *Object is a JSON object, *Array a JSON array;
//   - anything else is a function value.
//
// Go integers handed in as input or bindings are converted to float64 by
// FromGo.

// Null is JSON null. Undefined is Go nil.
type Null struct{}

// Object is a JSON object that keeps JavaScript's key order: keys that are
// array indices first, ascending, then the rest in insertion order.
type Object struct {
	keys    []string
	vals    map[string]any
	indexes int // how many of keys, at the front, are array indices
}

// NewObject returns an empty object.
func NewObject() *Object {
	return &Object{vals: map[string]any{}}
}

func newObjectCap(n int) *Object {
	return &Object{vals: make(map[string]any, n), keys: make([]string, 0, n)}
}

// Get returns the value under key and whether the key is present.
func (o *Object) Get(key string) (any, bool) {
	v, ok := o.vals[key]
	return v, ok
}

// Set stores value under key, keeping the key's place when it exists.
func (o *Object) Set(key string, value any) {
	if _, ok := o.vals[key]; ok {
		o.vals[key] = value
		return
	}
	o.vals[key] = value
	idx, isIndex := arrayIndex(key)
	if !isIndex {
		o.keys = append(o.keys, key)
		return
	}
	at, _ := slices.BinarySearchFunc(o.keys[:o.indexes], idx, func(k string, target uint64) int {
		v, _ := arrayIndex(k)
		switch {
		case v < target:
			return -1
		case v > target:
			return 1
		}
		return 0
	})
	o.keys = slices.Insert(o.keys, at, key)
	o.indexes++
}

// Delete removes key.
func (o *Object) Delete(key string) {
	if _, ok := o.vals[key]; !ok {
		return
	}
	delete(o.vals, key)
	i := slices.Index(o.keys, key)
	if i < o.indexes {
		o.indexes--
	}
	o.keys = slices.Delete(o.keys, i, i+1)
}

// Keys returns the keys in JavaScript enumeration order. The slice is the
// object's own; callers must not change it.
func (o *Object) Keys() []string { return o.keys }

// Len returns the number of keys.
func (o *Object) Len() int { return len(o.keys) }

// arrayIndex reports whether key is a canonical array index (0 to 2^32-2),
// which JavaScript enumerates before other keys.
func arrayIndex(key string) (uint64, bool) {
	if key == "" || len(key) > 10 || (len(key) > 1 && key[0] == '0') {
		return 0, false
	}
	for i := range len(key) {
		if key[i] < '0' || key[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(key, 10, 64)
	if err != nil || v >= math.MaxUint32 {
		return 0, false
	}
	return v, true
}

// Array is a JSON array. The unexported flags carry the evaluator's
// sequence bookkeeping, which jsonata-js keeps as properties on its arrays.
type Array struct {
	Items []any

	sequence      bool // a result sequence, flattened and unwrapped when it holds one item
	keepSingleton bool // a sequence of one item that stays an array ([] on a step)
	cons          bool // built by an array constructor
	tupleStream   bool // holds tuples, not values
	outerWrapper  bool // the input array wrapped as a sequence of one
}

// NewArray returns an array holding items.
func NewArray(items ...any) *Array { return &Array{Items: items} }

func newSequence(items ...any) *Array { return &Array{Items: items, sequence: true} }

func (a *Array) push(v any) { a.Items = append(a.Items, v) }

// tuple is one binding of a tuple stream: the context under "@" plus the
// focus, index and ancestor variables bound by the steps so far.
type tuple map[string]any

func (t tuple) clone() tuple {
	c := make(tuple, len(t)+1)
	maps.Copy(c, t)
	return c
}

// isFunction reports whether v is a function value of any kind.
func isFunction(v any) bool {
	switch v.(type) {
	case *lambda, *native, *goFunc:
		return true
	}
	return false
}

// isNumeric reports whether v is a number, and fails D1001 for an infinite
// one, as utils.isNumeric does.
func isNumeric(v any) (bool, error) {
	f, ok := v.(float64)
	if !ok || math.IsNaN(f) {
		return false, nil
	}
	if math.IsInf(f, 0) {
		return false, &Error{Code: "D1001", Value: f}
	}
	return true, nil
}

func isArrayOfStrings(v any) bool {
	a, ok := v.(*Array)
	if !ok {
		return false
	}
	for _, it := range a.Items {
		if _, ok := it.(string); !ok {
			return false
		}
	}
	return true
}

func isArrayOfNumbers(v any) (bool, error) {
	a, ok := v.(*Array)
	if !ok {
		return false, nil
	}
	for _, it := range a.Items {
		n, err := isNumeric(it)
		if err != nil {
			return false, err
		}
		if !n {
			return false, nil
		}
	}
	return true, nil
}

// isDeepEqual is utils.isDeepEqual: values by value, objects and arrays by
// structure with keys in any order, functions by identity.
func isDeepEqual(lhs, rhs any) bool {
	switch l := lhs.(type) {
	case nil:
		return rhs == nil
	case Null:
		_, ok := rhs.(Null)
		return ok
	case bool:
		r, ok := rhs.(bool)
		return ok && l == r
	case float64:
		r, ok := rhs.(float64)
		return ok && l == r
	case string:
		r, ok := rhs.(string)
		return ok && l == r
	case *Array:
		r, ok := rhs.(*Array)
		if !ok {
			return false
		}
		if l == r {
			return true
		}
		if len(l.Items) != len(r.Items) {
			return false
		}
		for i := range l.Items {
			if !isDeepEqual(l.Items[i], r.Items[i]) {
				return false
			}
		}
		return true
	case *Object:
		r, ok := rhs.(*Object)
		if !ok {
			return false
		}
		if l == r {
			return true
		}
		if l.Len() != r.Len() {
			return false
		}
		for _, k := range l.keys {
			rv, ok := r.vals[k]
			if !ok || !isDeepEqual(l.vals[k], rv) {
				return false
			}
		}
		return true
	}
	return lhs == rhs
}

// strictEqual is JavaScript's ===: primitives by value, the rest by identity.
func strictEqual(lhs, rhs any) bool {
	switch l := lhs.(type) {
	case *Array:
		r, ok := rhs.(*Array)
		return ok && l == r
	case *Object:
		r, ok := rhs.(*Object)
		return ok && l == r
	case float64, string, bool, Null, nil:
		return lhs == rhs
	}
	return lhs == rhs
}

// jsTruthy is JavaScript's truthiness, which the sort comparator and a few
// argument checks use instead of $boolean.
func jsTruthy(v any) bool {
	switch t := v.(type) {
	case nil, Null:
		return false
	case bool:
		return t
	case float64:
		return t != 0 && !math.IsNaN(t)
	case string:
		return t != ""
	}
	return true
}

// typeSymbol is the signature symbol of a value: s n b l a o f, or m when it
// is undefined.
func typeSymbol(v any) byte {
	switch v.(type) {
	case nil:
		return 'm'
	case string:
		return 's'
	case float64:
		return 'n'
	case bool:
		return 'b'
	case Null:
		return 'l'
	case *Array:
		return 'a'
	case *lambda, *native, *goFunc:
		return 'f'
	}
	return 'o'
}

// objectKeys is utils.keys: an object's keys, an array's indices, otherwise none.

// propertyOf reads property key of v the way JavaScript would for the values
// jsonata.js indexes: an object's own key, or an array's index.
func propertyOf(v any, key string) any {
	switch t := v.(type) {
	case *Object:
		return t.vals[key]
	case *Array:
		if i, ok := arrayIndex(key); ok && i < uint64(len(t.Items)) {
			return t.Items[i]
		}
	default:
	}
	return nil
}
