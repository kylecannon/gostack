package jsonata

import (
	"cmp"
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
// Evaluate converts nothing: a Go integer has to go through FromGo, which
// makes it a float64, before it is passed as input or a binding.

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

// orderedObject is an object of vals, whose keys are given in insertion
// order, each once. The object takes both over. It puts the keys that are array indices in order with one sort,
// where a Set for each key would move every later index each time. It ticks
// st, and aborts when st stops the evaluation.
func orderedObject(st *evalState, keys []string, vals map[string]any) *Object {
	must(st.work(len(keys)))
	type indexKey struct {
		index uint64
		key   string
	}
	var indexes []indexKey
	for _, k := range keys {
		if i, ok := arrayIndex(k); ok {
			indexes = append(indexes, indexKey{i, k})
		}
	}
	if len(indexes) == 0 {
		return &Object{keys: keys, vals: vals}
	}
	slices.SortFunc(indexes, func(a, b indexKey) int {
		st.mustTick()
		return cmp.Compare(a.index, b.index)
	})
	ordered := make([]string, 0, len(keys))
	for _, i := range indexes {
		ordered = append(ordered, i.key)
	}
	for _, k := range keys {
		if _, ok := arrayIndex(k); !ok {
			ordered = append(ordered, k)
		}
	}
	return &Object{keys: ordered, vals: vals, indexes: len(indexes)}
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

// isArrayOfStrings counts one tick of st's work for each item it looks at.
func isArrayOfStrings(st *evalState, v any) (bool, error) {
	a, ok := v.(*Array)
	if !ok {
		return false, nil
	}
	err := st.work(len(a.Items))
	if err != nil {
		return false, err
	}
	for _, it := range a.Items {
		if _, ok := it.(string); !ok {
			return false, nil
		}
	}
	return true, nil
}

// isArrayOfNumbers counts one tick of st's work for each item it looks at.
func isArrayOfNumbers(st *evalState, v any) (bool, error) {
	a, ok := v.(*Array)
	if !ok {
		return false, nil
	}
	err := st.work(len(a.Items))
	if err != nil {
		return false, err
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
// structure with keys in any order, functions by identity. Each member and
// each 4 KiB of string it compares ticks st, so comparing two large values
// that share structure can still time out; past maxValueDepth it aborts
// with D1011.
func isDeepEqual(st *evalState, lhs, rhs any) bool {
	return deepEqual(st, lhs, rhs, 0)
}

func deepEqual(st *evalState, lhs, rhs any, depth int) bool {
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
		if ok {
			must(st.work(stringWork(l, r)))
		}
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
		enterValue(st, depth)
		must(st.work(len(l.Items)))
		for i := range l.Items {
			if !deepEqual(st, l.Items[i], r.Items[i], depth+1) {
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
		enterValue(st, depth)
		must(st.work(len(l.keys)))
		for _, k := range l.keys {
			rv, ok := r.vals[k]
			if !ok || !deepEqual(st, l.vals[k], rv, depth+1) {
				return false
			}
		}
		return true
	}
	return lhs == rhs
}

// enterValue is the check a recursive value walker with no error result
// makes on entering an object or array: it ticks st and aborts with D1011
// past maxValueDepth.
func enterValue(st *evalState, depth int) {
	if depth > maxValueDepth {
		panic(abort{depthError()})
	}
	st.mustTick()
}

// settle readies a result for the caller. It clears the evaluator's flags
// on the arrays the evaluation built, so that a result reads the same as
// the JSON it stands for when it is evaluated again, and it fails when the
// result is nested deeper than maxValueDepth or would hold more than
// MaxLength values once written out with its shared parts copied, which
// ToGo and any JSON encoder do. Input arrays never carry a flag, so settle
// writes only to arrays this evaluation made.
func settle(v any, st *evalState) error {
	switch v.(type) {
	case *Array, *Object:
	default:
		return nil
	}
	type pending struct {
		v    any
		next int // the next child to visit
		size int // the values in the children visited so far, plus this one
	}
	sizes := map[any]int{}
	stack := []pending{{v: v, size: 1}}
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		child, ok := childAt(top.v, top.next)
		if ok {
			top.next++
			switch child.(type) {
			case *Array, *Object:
				n, seen := sizes[child]
				if !seen {
					if len(stack) >= maxValueDepth {
						return depthError()
					}
					err := st.tick()
					if err != nil {
						return err
					}
					stack = append(stack, pending{v: child, size: 1})
					continue
				}
				top.size += n
			default:
				err := st.tick()
				if err != nil {
					return err
				}
				top.size++
			}
			if top.size > st.maxLength {
				return &Error{Code: "D2015", Value: float64(st.maxLength)}
			}
			continue
		}
		if a, ok := top.v.(*Array); ok && (a.sequence || a.keepSingleton || a.cons || a.tupleStream || a.outerWrapper) {
			a.sequence, a.keepSingleton, a.cons, a.tupleStream, a.outerWrapper = false, false, false, false, false
		}
		n := top.size
		sizes[top.v] = n
		stack = stack[:len(stack)-1]
		if len(stack) > 0 {
			parent := &stack[len(stack)-1]
			parent.size += n
			if parent.size > st.maxLength {
				return &Error{Code: "D2015", Value: float64(st.maxLength)}
			}
		}
	}
	return nil
}

// childAt is the i-th member of an array or value of an object, in order.
func childAt(v any, i int) (any, bool) {
	switch t := v.(type) {
	case *Array:
		if i < len(t.Items) {
			return t.Items[i], true
		}
	case *Object:
		if i < len(t.keys) {
			return t.vals[t.keys[i]], true
		}
	default:
	}
	return nil, false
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
