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
// timeout and the context.
func (s *evalState) tick() error {
	s.ticks++
	if s.ticks&0xff != 0 {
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

// maxValueDepth bounds how deep the value walkers (JSON writing, deep
// equality, descendants, lookup, the result check) follow nesting, so that
// a value an expression nests one level per loop iteration cannot exhaust
// the goroutine stack. It is ten times DecodeJSON's limit on input.
const maxValueDepth = 10 * maxJSONDepth

// depthError is the D1011 a value walker fails with past maxValueDepth.
func depthError() *Error { return &Error{Code: "D1011", Value: float64(maxValueDepth)} }
