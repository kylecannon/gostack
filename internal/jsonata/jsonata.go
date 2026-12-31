// Package jsonata is a JSONata 2.x evaluator, ported from jsonata-js 2.3.0
// and checked against that release's test suite.
//
// Values follow the JSON model: nil is undefined, Null is JSON null, and
// numbers are float64. Objects and arrays are *Object and *Array, built by
// DecodeJSON or FromGo; ToGo turns a result back into plain Go values.
//
// Four error codes are gostack's own, for what jsonata-js leaves to the
// JavaScript engine or never bounds: D1015 (a transform that would make an
// object contain itself), D2015 and D2017 (MaxLength; see Options), and
// D3143 (a picture longer than 4096 characters, or asking for more digits or
// grouping separators than that, given to $formatInteger, $formatNumber or
// $fromMillis).
//
// An evaluation's time is bounded by Options.Timeout and the context, and
// each value it builds by MaxLength. The timeout and the context's deadline
// fail the evaluation with D1012, which unwraps to
// context.DeadlineExceeded for the deadline; a cancelled context fails it
// with an error wrapping context.Canceled.
//
// The evaluator counts its work in ticks and looks at the clock and the
// context each time the count passes a multiple of 256. The tests in
// ticks_internal_test.go run every builtin whose work grows with its input,
// and the operators and path stages listed there, on large input, and check
// that each counts ticks in proportion to its input: one for each item or
// each 4 KiB of string, to within a factor of four. All but the single-pass
// cases, which chargedOnce names there, must also look at the clock at least
// once for every 1024 of those units, counted over the whole call. A
// single-pass case may look once.
//
// The timeout is a guard against an expression that runs away, not a hard
// limit. An evaluation can run past it in these ways:
//
//   - Work that is a single pass, such as a copy, a byte search, a sum or a
//     conversion the standard library makes, is not stopped part way.
//   - The tests count ticks and looks over a whole call. They do not
//     measure the longest stretch between two looks, nor check a second pass
//     in the same call on its own, so a loop on input of an unusual shape,
//     such as very long strings, may still run long between looks.
//   - A registered function is not stopped while it runs; see
//     RegisterFunction.
//
// The total memory an evaluation holds is not capped: many values, each
// within MaxLength, can together take as much as the time allows. A caller
// that evaluates expressions it does not trust must set a Timeout or pass a
// context with a deadline, and needs a limit outside this package, such as
// a process it can end, where running past the timeout would matter.
package jsonata

import (
	"context"
	"fmt"
	"runtime/debug"
	"time"
)

// DefaultMaxDepth bounds the evaluator's recursion when Options leaves
// MaxDepth unset. jsonata-js relies on the JavaScript stack for this.
const DefaultMaxDepth = 10000

// Options are the guardrails of an evaluation, jsonata-js's timeout and
// stack options.
type Options struct {
	// Timeout fails the evaluation with D1012 once it has run this long, as
	// a deadline on the context does. Zero means no timeout, which leaves an
	// evaluation that the context cannot stop free to run forever: set it
	// for an expression you do not trust.
	Timeout time.Duration
	// MaxDepth fails the evaluation with D1011 once expressions nest this
	// deep. Zero means DefaultMaxDepth.
	MaxDepth int
	// MaxLength bounds the size of what an evaluation builds: a string
	// longer than four bytes per allowed character (4×MaxLength bytes, the
	// most MaxLength characters can take in UTF-8) fails D2017, and an array
	// with more items, or a result that would hold more values once written
	// out, fails D2015. A path's tuple stream counts 16 values for each
	// tuple, and 16 for each variable a tuple binds past its context when
	// the step made that tuple as the only one from the tuple it read; a
	// $fromMillis or $toMillis picture counts 16 for each part past its
	// 4096th. Zero means DefaultMaxLength.
	//
	// MaxLength bounds each value on its own, with two gaps: a step that
	// makes several tuples from each it reads, a join, counts 16 for each
	// whatever it binds, so a join of many variables holds more than its
	// count; and an object that $merge or a group-by builds is not checked
	// until it is part of the result. MaxLength does not cap the memory an
	// evaluation holds in all: that is bounded only by what the evaluation
	// can build before Timeout or the context stops it.
	MaxLength int
}

// DefaultMaxLength is MaxLength when Options leaves it unset: 16Mi
// characters of string, or 16Mi array items. jsonata-js has no such bound below the
// JavaScript engine's own string limit.
const DefaultMaxLength = 1 << 24

// Expression is a compiled JSONata expression. It is safe for concurrent
// evaluation once Assign and RegisterFunction calls are done.
type Expression struct {
	ast      *node
	options  Options
	bindings map[string]any
}

var builtins = newBuiltins()

// Compile parses a JSONata expression. A syntax error is an *Error.
func Compile(expr string, options Options) (*Expression, error) {
	ast, err := parse(expr)
	if err != nil {
		e := asError(err)
		if e != nil {
			e.populate()
		}
		return nil, err
	}
	return &Expression{ast: ast, options: options, bindings: map[string]any{}}, nil
}

// Assign binds a variable for every later evaluation.
func (e *Expression) Assign(name string, value any) {
	e.bindings[name] = value
}

// RegisterFunction binds a Go function as $name. The signature uses
// JSONata's signature syntax, such as "<s-n?:s>", and may be empty.
//
// fn is given a context that is done when the evaluation's time is up: it
// carries the context passed to Evaluate, and Options.Timeout as a
// deadline. The evaluation cannot stop fn while it runs, so fn owes its
// own bound: it must return once ctx is done, and any loop of its over
// input-sized data must look at ctx as it goes. When fn returns, the
// evaluation checks the timeout and the context at once, so a call that
// ran out the time fails D1012 (or with the context's error when it was
// cancelled) whatever fn returned. What it returns is held to MaxLength as
// a builtin's result is, a string failing D2017 and an array D2015 when it
// is too long.
func (e *Expression) RegisterFunction(name, sig string, fn func(ctx context.Context, args []any) (any, error)) error {
	var parsed *signature
	arity := 0
	if sig != "" {
		s, err := parseSignature(sig)
		if err != nil {
			err.populate()
			return err
		}
		parsed = s
		arity = len(s.params)
	}
	e.bindings[name] = &native{
		name:   name,
		arity:  arity,
		params: []string{"...args"},
		sig:    parsed,
		fn: func(c *callCtx, args []any) (any, error) {
			st := c.env.state
			result, err := fn(st.hostContext(), args)
			// The time first, so that fn returning ctx.Err() reads as the
			// evaluation's timeout.
			late := st.check()
			if late != nil {
				return nil, late
			}
			if err != nil {
				return nil, err
			}
			return result, nil
		},
	}
	return nil
}

// Evaluate runs the expression against input, with bindings as extra
// variables. Input and bindings must already be in the package's value
// model (DecodeJSON or FromGo); Evaluate never writes to them. A JSONata
// error is an *Error with its message filled in. A Go panic inside the
// evaluator, such as one from a registered function, comes back as an error
// that is not an *Error.
func (e *Expression) Evaluate(ctx context.Context, input any, bindings map[string]any) (any, error) {
	result, err := e.run(ctx, input, bindings)
	if err != nil {
		je := asError(err)
		if je != nil {
			je.populate()
		}
		return nil, err
	}
	return result, nil
}

// internalError is a Go panic that Evaluate recovered. Stack is where it
// happened, kept for a debugger rather than the message.
type internalError struct {
	value any
	stack []byte
}

func (e *internalError) Error() string {
	return fmt.Sprintf("jsonata: internal error: %v", e.value)
}

func (e *Expression) run(ctx context.Context, input any, bindings map[string]any) (any, error) {
	maxDepth := e.options.MaxDepth
	if maxDepth <= 0 {
		maxDepth = DefaultMaxDepth
	}
	maxLength := e.options.MaxLength
	if maxLength <= 0 {
		maxLength = DefaultMaxLength
	}
	now := time.Now()
	state := &evalState{
		ctx: ctx, maxDepth: maxDepth, maxLength: maxLength,
		start: now, timeout: e.options.Timeout, timestamp: now,
	}
	return e.runIn(state, input, bindings)
}

// runIn is run in the state given, which the tests make themselves to read
// what the evaluation counted.
func (e *Expression) runIn(state *evalState, input any, bindings map[string]any) (result any, err error) {
	defer func() {
		if state.hostCancel != nil {
			state.hostCancel()
		}
		r := recover()
		if r == nil {
			return
		}
		if a, ok := r.(abort); ok {
			result, err = nil, a.err
			return
		}
		result, err = nil, &internalError{value: r, stack: debug.Stack()}
	}()
	root := &frame{state: state, global: builtins}
	env := newFrame(root)
	for k, v := range e.bindings {
		env.bind(k, v)
	}
	exec := newFrame(env)
	for k, v := range bindings {
		exec.bind(k, v)
	}
	exec.bind("$", input)
	if a, ok := input.(*Array); ok && !a.sequence {
		input = &Array{Items: []any{a}, sequence: true, outerWrapper: true}
	}
	result, err = evaluate(e.ast, input, exec)
	if err != nil {
		return nil, err
	}
	err = settle(result, state)
	if err != nil {
		return nil, err
	}
	return result, nil
}
