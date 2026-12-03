package jsonata

import (
	"context"
	"fmt"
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
}

// guard runs on every evaluate, as environment.base.guardrails does.
func (s *evalState) guard() error {
	if s.maxDepth > 0 && s.depth > s.maxDepth {
		return &Error{Code: "D1011", Value: float64(s.maxDepth)}
	}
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
