// Package jsonata is a JSONata 2.x evaluator, ported from jsonata-js 2.3.0
// and checked against that release's test suite.
//
// Values follow the JSON model: nil is undefined, Null is JSON null, and
// numbers are float64. Objects and arrays are *Object and *Array, built by
// DecodeJSON or FromGo; ToGo turns a result back into plain Go values.
package jsonata

import (
	"context"
	"time"
)

// DefaultMaxDepth bounds the evaluator's recursion when Options leaves
// MaxDepth unset. jsonata-js relies on the JavaScript stack for this.
const DefaultMaxDepth = 10000

// Options are the guardrails of an evaluation, jsonata-js's timeout and
// stack options.
type Options struct {
	// Timeout fails the evaluation with D1012 once it has run this long.
	Timeout time.Duration
	// MaxDepth fails the evaluation with D1011 once expressions nest this
	// deep. Zero means DefaultMaxDepth.
	MaxDepth int
}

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
func (e *Expression) RegisterFunction(name, sig string, fn func(args []any) (any, error)) error {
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
		fn:     func(_ *callCtx, args []any) (any, error) { return fn(args) },
	}
	return nil
}

// Evaluate runs the expression against input, with bindings as extra
// variables. A JSONata error is an *Error with its message filled in.
func (e *Expression) Evaluate(ctx context.Context, input any, bindings map[string]any) (any, error) {
	maxDepth := e.options.MaxDepth
	if maxDepth <= 0 {
		maxDepth = DefaultMaxDepth
	}
	now := time.Now()
	state := &evalState{ctx: ctx, maxDepth: maxDepth, start: now, timeout: e.options.Timeout, timestamp: now}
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
	result, err := evaluate(e.ast, input, exec)
	if err != nil {
		je := asError(err)
		if je != nil {
			je.populate()
		}
		return nil, err
	}
	return result, nil
}
