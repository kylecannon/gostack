package jsonata

import (
	"context"
	"fmt"
	"math"
	"slices"
	"time"
)

// frame is one scope of variable bindings. A binding to undefined still
// shadows the enclosing scope, as hasOwnProperty does in jsonata.js.
type frame struct {
	names  []string
	vals   []any
	parent *frame
	state  *evalState
	global map[string]any // the root frame's bindings: the builtins
}

func newFrame(parent *frame) *frame {
	f := &frame{parent: parent}
	if parent != nil {
		f.state = parent.state
	}
	return f
}

func (f *frame) bind(name string, v any) {
	for i, n := range f.names {
		if n == name {
			f.vals[i] = v
			return
		}
	}
	f.names = append(f.names, name)
	f.vals = append(f.vals, v)
}

func (f *frame) lookup(name string) any {
	for fr := f; fr != nil; fr = fr.parent {
		for i, v := range slices.Backward(fr.names) {
			if v == name {
				return fr.vals[i]
			}
		}
		if fr.global != nil {
			if v, ok := fr.global[name]; ok {
				return v
			}
		}
	}
	return nil
}

// callSite is the token and position jsonata.js writes onto a function
// object when it is invoked, which later errors from that function report.
type callSite struct {
	token    any
	position int
	hasPos   bool
}

// evalState is the state of one evaluation: the guardrails, the fixed
// timestamp that $now() and $millis() report, and the call sites.
type evalState struct {
	ctx       context.Context //nolint:containedctx // the context of the one Evaluate call this state lives for
	depth     int
	maxDepth  int
	start     time.Time
	timeout   time.Duration
	timestamp time.Time
	ticks     int
	sites     map[any]*callSite
	maxLength int
	// spent is the bytes charged so far against budget: every string,
	// array, object, tuple and frame the evaluation builds, kept or not.
	spent  int
	budget int
}

// guard runs on every evaluate, as environment.base.guardrails does.
func (s *evalState) guard() error {
	if s.maxDepth > 0 && s.depth > s.maxDepth {
		return &Error{Code: "D1011", Value: float64(s.maxDepth)}
	}
	return s.tick()
}

// tick is guard without the depth check, for the loops inside builtins and
// value walkers that do not call evaluate: every 256th call checks the
// timeout and the context. A nil state, outside an evaluation, never stops.
func (s *evalState) tick() error {
	return s.work(1)
}

// work is tick for n steps at once, for a loop whose steps each do more than
// a tick's worth, such as a copy of a long string: the timeout is checked
// each time the count passes a multiple of 256.
func (s *evalState) work(n int) error {
	if s == nil {
		return nil
	}
	before := s.ticks
	s.ticks += n
	if before>>8 == s.ticks>>8 {
		return nil
	}
	if s.timeout > 0 && time.Since(s.start) > s.timeout {
		return &Error{Code: "D1012", Value: float64(s.timeout.Milliseconds())}
	}
	if s.ctx != nil {
		err := s.ctx.Err()
		if err != nil {
			return fmt.Errorf("evaluate: %w", err)
		}
	}
	return nil
}

func (s *evalState) site(fn any) *callSite {
	if s.sites == nil {
		return nil
	}
	return s.sites[fn]
}

func (s *evalState) setSite(fn any, token any, setToken bool, position int, hasPos bool) {
	if s.sites == nil {
		s.sites = map[any]*callSite{}
	}
	cs := s.sites[fn]
	if cs == nil {
		cs = &callSite{}
		s.sites[fn] = cs
	}
	if setToken {
		cs.token = token
	}
	cs.position = position
	cs.hasPos = hasPos
}

// abort carries an error out of a helper that has no error result, such as
// isDeepEqual. Evaluate recovers it and returns the error.
type abort struct{ err error }

// mustTick is tick for a helper with no error result. A nil state, outside
// an evaluation, never stops.
func (s *evalState) mustTick() {
	if s == nil {
		return
	}
	err := s.tick()
	if err != nil {
		panic(abort{err})
	}
}

// checkString fails D2017 when a string of n bytes could hold more than
// MaxLength characters, which is when n passes stringLimit.
func (s *evalState) checkString(n int) error {
	if s == nil {
		return nil
	}
	if limit := s.stringLimit(); n > limit {
		return &Error{Code: "D2017", Value: float64(limit)}
	}
	return nil
}

// stringLimit is MaxLength in bytes: four, the most UTF-8 spends on one
// character, for each character MaxLength allows.
func (s *evalState) stringLimit() int {
	if s == nil {
		return bytesFor(DefaultMaxLength)
	}
	return bytesFor(s.maxLength)
}

func bytesFor(chars int) int {
	if chars > math.MaxInt/4 {
		return math.MaxInt
	}
	return 4 * chars
}

// checkArray fails D2015 when an array of n items would pass MaxLength.
func (s *evalState) checkArray(n int) error {
	if s != nil && n > s.maxLength {
		return &Error{Code: "D2015", Value: float64(s.maxLength)}
	}
	return nil
}

// checkValue is checkString or checkArray for a value a builtin returned.
func (s *evalState) checkValue(v any) error {
	switch t := v.(type) {
	case string:
		return s.checkString(len(t))
	case *Array:
		return s.checkArray(len(t.Items))
	}
	return nil
}

// The bytes each kind of value is charged against the memory budget, at
// least what Go allocates for it, measured on go1.26: a string its length;
// an array item its interface slot and the box a number takes; an object or
// a tuple its map, and each key its map slot and, for an object, its place in
// the key order, with the garbage that growing the map one key at a time
// leaves; a frame its bindings, two slices that grow the same way.
const (
	itemBytes          = 24
	objectBytes        = 320
	objectKeyBytes     = 192
	tupleBytes         = 320
	tupleBindingBytes  = 80
	frameBytes         = 96
	frameBindingBytes  = 64
	budgetPerMaxLength = 2 * itemBytes
)

// budgetFor is the memory budget of an evaluation whose MaxLength is
// maxLength: 48 bytes for each value MaxLength allows, 768 MiB by default,
// so that an array of numbers at MaxLength fits twice, as it does when one
// step copies another's result: [1..n] builds a range and copies it into
// the array the brackets make.
func budgetFor(maxLength int) int {
	if maxLength > math.MaxInt/budgetPerMaxLength {
		return math.MaxInt
	}
	return budgetPerMaxLength * maxLength
}

// charge counts n bytes against the evaluation's memory budget, failing
// with code once the evaluation has built more than the budget in all, and
// counts the copy as work for the timeout: one tick, and one more per
// 4 KiB, so that a loop whose only check is a charge still ticks. Callers
// charge before they allocate, so that a loop that would build past the
// budget stops first. A nil state, outside an evaluation, never stops.
func (s *evalState) charge(n int, code string) error {
	if s == nil || n <= 0 {
		return nil
	}
	if n > s.budget-s.spent {
		s.spent = s.budget
		return &Error{Code: code, Value: float64(s.budget), budget: s.budget}
	}
	s.spent += n
	return s.work(1 + n>>12)
}

// left is the budget not yet charged, or -1 for a nil state, which has no
// budget.
func (s *evalState) left() int {
	if s == nil {
		return -1
	}
	return s.budget - s.spent
}

// chargeString charges a string of n bytes; past the budget it fails D2017.
func (s *evalState) chargeString(n int) error { return s.charge(n, "D2017") }

// chargeBuilder charges n bytes written to a strings.Builder, which
// allocates about twice what it holds as it doubles; past the budget it
// fails D2017.
func (s *evalState) chargeBuilder(n int) error {
	if n > math.MaxInt/2 {
		n = math.MaxInt / 2
	}
	return s.charge(2*n, "D2017")
}

// chargeItems charges n array items; past the budget it fails D2015.
func (s *evalState) chargeItems(n int) error {
	if n > math.MaxInt/itemBytes {
		n = math.MaxInt / itemBytes
	}
	return s.charge(n*itemBytes, "D2015")
}

// chargeObject charges an object of keys keys; past the budget it fails
// D2015.
func (s *evalState) chargeObject(keys int) error {
	return s.charge(objectBytes+keys*objectKeyBytes, "D2015")
}

// chargeKeys charges keys more keys set on an object already charged.
func (s *evalState) chargeKeys(keys int) error {
	return s.charge(keys*objectKeyBytes, "D2015")
}

// chargeTuple charges one tuple of bindings bindings; past the budget it
// fails D2015.
func (s *evalState) chargeTuple(bindings int) error {
	return s.charge(tupleBytes+bindings*tupleBindingBytes, "D2015")
}

// chargeFrame charges a frame of bindings bindings; past the budget it
// fails D2015.
func (s *evalState) chargeFrame(bindings int) error {
	return s.charge(frameBytes+bindings*frameBindingBytes, "D2015")
}

// push charges one item and appends v to a.
func (s *evalState) push(a *Array, v any) error {
	err := s.chargeItems(1)
	if err != nil {
		return err
	}
	a.push(v)
	return nil
}

// newString is checkString and chargeString for a string of n bytes about
// to be built.
func (s *evalState) newString(n int) error {
	err := s.checkString(n)
	if err != nil {
		return err
	}
	return s.chargeString(n)
}

// must carries err out of a helper with no error result, as mustTick does.
func must(err error) {
	if err != nil {
		panic(abort{err})
	}
}

// maxValueDepth bounds how deep the value walkers (JSON writing, deep
// equality, descendants, lookup, the result check) follow nesting, so that
// a value an expression nests one level per loop iteration cannot exhaust
// the goroutine stack. It is ten times DecodeJSON's limit on input.
const maxValueDepth = 10 * maxJSONDepth

// depthError is the D1011 a value walker fails with past maxValueDepth.
func depthError() *Error { return &Error{Code: "D1011", Value: float64(maxValueDepth)} }
