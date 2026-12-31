package jsonata

import (
	"context"
	"errors"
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
// timestamp that $now() and $millis() report, and the call sites of the
// shared functions (see ownSite).
type evalState struct {
	ctx       context.Context //nolint:containedctx // the context of the one Evaluate call this state lives for
	depth     int
	maxDepth  int
	start     time.Time
	timeout   time.Duration
	timestamp time.Time
	ticks     int
	checks    int // how many times work looked at the clock and the context
	// stopAt, when positive, fails the evaluation with D1012 at that many
	// checks, as if the timeout had passed: the tests stop an evaluation
	// by its work rather than by the clock.
	stopAt    int
	sites     map[any]*callSite
	maxLength int
	// hostCtx is the context a registered function gets, made on the first
	// call; runIn calls hostCancel when the evaluation ends.
	hostCtx    context.Context //nolint:containedctx // lives as long as ctx above
	hostCancel context.CancelFunc
}

// hostContext is the context for a registered function: ctx, or
// context.Background() when there is none, ending at the timeout too when
// one is set.
func (s *evalState) hostContext() context.Context {
	if s.hostCtx != nil {
		return s.hostCtx
	}
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if s.timeout > 0 {
		ctx, s.hostCancel = context.WithDeadline(ctx, s.start.Add(s.timeout))
	}
	s.hostCtx = ctx
	return ctx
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
	return s.check()
}

// check looks at the clock and the context now: D1012 once the timeout or
// the context's deadline has passed, and an error wrapping ctx.Err() once
// the context is cancelled.
func (s *evalState) check() error {
	s.checks++
	// At the timeout and not only past it: hostContext ends at that instant.
	if s.timeout > 0 && time.Since(s.start) >= s.timeout || s.stopAt > 0 && s.checks >= s.stopAt {
		return &Error{Code: "D1012", Value: float64(s.timeout.Milliseconds())}
	}
	if s.ctx == nil {
		return nil
	}
	err := s.ctx.Err()
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		var ms float64
		if deadline, ok := s.ctx.Deadline(); ok {
			ms = float64(max(0, deadline.Sub(s.start).Milliseconds()))
		}
		return &Error{Code: "D1012", Value: ms, cause: err}
	}
	return fmt.Errorf("evaluate: %w", err)
}

// stoppable reports whether anything can stop the evaluation: a timeout,
// or a context that can be cancelled.
func (s *evalState) stoppable() bool {
	return s.timeout > 0 || s.ctx != nil && s.ctx.Done() != nil
}

// ownSite is where fn keeps its call site in s, when s made fn: the site
// then goes when fn does, so that an evaluation making a function on each
// of many iterations does not keep them all. It is nil for a function s did
// not make, a builtin or registered one that evaluations share, whose site
// s keeps in s.sites.
func (s *evalState) ownSite(fn any) **callSite {
	switch f := fn.(type) {
	case *lambda:
		if f.env != nil && f.env.state == s {
			return &f.site
		}
	case *native:
		if f.owner == s {
			return &f.site
		}
	case *goFunc:
		if f.owner == s {
			return &f.site
		}
	default:
	}
	return nil
}

func (s *evalState) site(fn any) *callSite {
	if own := s.ownSite(fn); own != nil {
		return *own
	}
	return s.sites[fn]
}

func (s *evalState) setSite(fn any, token any, setToken bool, position int, hasPos bool) {
	var cs *callSite
	if own := s.ownSite(fn); own != nil {
		if *own == nil {
			*own = &callSite{}
		}
		cs = *own
	} else {
		if s.sites == nil {
			s.sites = map[any]*callSite{}
		}
		cs = s.sites[fn]
		if cs == nil {
			cs = &callSite{}
			s.sites[fn] = cs
		}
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

// push appends v to a, failing D2015 first when a would pass MaxLength,
// and ticks: a loop that builds an array one item at a time is a loop over
// input-sized data.
func (s *evalState) push(a *Array, v any) error {
	err := s.checkArray(len(a.Items) + 1)
	if err == nil {
		err = s.tick()
	}
	if err != nil {
		return err
	}
	a.push(v)
	return nil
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
