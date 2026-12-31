package asl

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kylecannon/gostack/internal/jsonata"
)

// JSONata states. A string "{% ... %}" anywhere in a field that takes an
// expression is one. They are compiled with the definition and read $states
// and the workflow variables as bindings of the evaluation.

// The bounds of one expression.
const (
	// queryTimeout is how long an expression may run, the time AWS documents.
	queryTimeout = time.Second
	// queryMaxLength is the most items of an array, and characters of a
	// string, an expression may build.
	queryMaxLength = 1 << 20
)

// query is one compiled expression. It is never written once made, so
// executions share it.
type query struct {
	// text is the expression without its marks and the spaces around it, as
	// failures quote it, and field is where the state has it, "Output/a[0]".
	text  string
	field string
	// compiled is nil when text does not parse, and err is why: the state
	// that evaluates it fails, not the definition.
	compiled *jsonata.Expression
	err      error
	// names are the variables text may read, and states the members of
	// $states it may read.
	names  []string
	states statesMembers
}

// statesMembers is a set of the members of $states.
type statesMembers int

const (
	statesInput statesMembers = 1 << iota
	statesContext
	statesResult
	statesErrorOutput

	allStates = statesInput | statesContext | statesResult | statesErrorOutput
)

// statesNames are the members of $states by name, in the order the variable
// holds them.
var statesNames = []struct {
	name   string
	member statesMembers
}{
	{"input", statesInput}, {"context", statesContext}, {"result", statesResult}, {"errorOutput", statesErrorOutput},
}

// compileQuery compiles value, an expression with its marks, found at field.
func compileQuery(value, field string) *query {
	q := &query{text: strings.TrimSpace(value[len("{%") : len(value)-len("%}")]), field: field}

	compiled, err := jsonata.Compile(q.text, jsonata.Options{Timeout: queryTimeout, MaxLength: queryMaxLength})
	if err == nil {
		err = bindFunctions(compiled, q.text)
	}

	if err != nil {
		q.err = err

		return q
	}

	q.compiled = compiled
	q.findNames()

	return q
}

// findNames lists every $name in q's text, one inside a string or a comment
// too: a name too many costs a binding nothing reads.
func (q *query) findNames() {
	for i := 0; i < len(q.text); i++ {
		if q.text[i] != '$' {
			continue
		}

		start := i + 1

		end := start
		for end < len(q.text) && isQueryNameByte(q.text[end]) {
			end++
		}

		name := q.text[start:end]
		i = end - 1

		switch {
		case name == "" || name == "$":
			// $ and $$, the context an expression has none of here.
			i = max(i, start-1)
		case name == "states":
			q.states |= statesMemberOf(q.text[end:])
		case !slices.Contains(q.names, name):
			q.names = append(q.names, name)
		default:
		}
	}
}

func isQueryNameByte(c byte) bool {
	return isVariableByte(c) || c == '$' || c >= 0x80
}

// statesMemberOf is the member of $states that rest, the text after the
// variable, reads: all of them when it does not name one.
func statesMemberOf(rest string) statesMembers {
	const space = " \t\r\n"

	rest, dot := strings.CutPrefix(strings.TrimLeft(rest, space), ".")
	if !dot {
		return allStates
	}

	rest = strings.TrimLeft(rest, space)

	end := 0
	for end < len(rest) && isQueryNameByte(rest[end]) {
		end++
	}

	for _, s := range statesNames {
		if s.name == rest[:end] {
			return s.member
		}
	}

	return allStates
}

// queryTemplate is the value of a field of a JSONata state: any JSON, in
// which every expression, at any depth, gives way to its result. A part that
// holds none is one literal.
type queryTemplate struct {
	query   *query
	literal any
	// keys and parts are the members of an object, and parts alone the items
	// of an array.
	keys   []string
	parts  []*queryTemplate
	object bool
}

// compileTemplate compiles v, found at field.
func compileTemplate(v any, field string) *queryTemplate {
	t := &queryTemplate{}

	switch x := v.(type) {
	case string:
		if isJSONataExpression(x) {
			t.query = compileQuery(x, field)

			return t
		}
	case []any:
		for i := range x {
			t.parts = append(t.parts, compileTemplate(x[i], field+"["+itoa(int64(i))+"]"))
		}
	case *Object:
		t.object, t.keys = true, x.Keys()
		for _, k := range t.keys {
			t.parts = append(t.parts, compileTemplate(x.Value(k), field+"/"+k))
		}
	default:
	}

	if !slices.ContainsFunc(t.parts, func(p *queryTemplate) bool { return !p.isLiteral() }) {
		return &queryTemplate{literal: v}
	}

	return t
}

// isLiteral reports whether t holds no expression.
func (t *queryTemplate) isLiteral() bool { return t.query == nil && t.parts == nil }

// queryFields are the fields of a JSONata state, compiled, each nil when the
// state does not have it.
type queryFields struct {
	assign, output *queryTemplate
}

// queryField compiles the field name of o, nil when o has none.
func queryField(o *Object, name string) *queryTemplate {
	v, ok := o.Get(name)
	if !ok {
		return nil
	}

	return compileTemplate(v, name)
}

// Fields a JSONata state and its catchers and choice rules have.
const (
	fieldAssign = "Assign"
	fieldOutput = "Output"
)

func readQueries(o *Object) *queryFields {
	return &queryFields{assign: queryField(o, fieldAssign), output: queryField(o, fieldOutput)}
}

// queryRun is what an execution of a machine with JSONata states has for its
// expressions.
type queryRun struct {
	// turn is held for a whole turn, the time its expressions run included. It
	// comes before the execution's mu.
	turn sync.Mutex
	// ctx is cancelled when the execution is stopped or has ended.
	ctx    context.Context //nolint:containedctx // lives as long as the execution, which no call's context bounds.
	cancel context.CancelFunc
	// stop is the stop that cancelled ctx, for the turn an expression holds
	// up to apply.
	stop atomic.Pointer[stopRequest]
	// constant are the members of the context object that stay the same, as
	// the engine holds them. The turn guards it.
	constant map[*Object]any
}

func newQueryRun() *queryRun {
	ctx, cancel := context.WithCancel(context.Background())

	return &queryRun{ctx: ctx, cancel: cancel, constant: map[*Object]any{}}
}

// interrupt ends the expression that is running, if one is, for req.
func (r *queryRun) interrupt(req *stopRequest) {
	if r != nil && r.stop.CompareAndSwap(nil, req) {
		r.cancel()
	}
}

// context is ctx, the context object of a frame, as the engine holds it. Its
// Execution and StateMachine members are one value for every frame of the
// execution, and the execution's input is in the first.
func (r *queryRun) context(ctx *Object) *jsonata.Object {
	o := jsonata.NewObject()

	for _, k := range ctx.Keys() {
		v := ctx.Value(k)

		member, ok := v.(*Object)
		if !ok || k != "Execution" && k != "StateMachine" {
			o.Set(k, toQuery(v))

			continue
		}

		c, ok := r.constant[member]
		if !ok {
			c = toQuery(member)
			r.constant[member] = c
		}

		o.Set(k, c)
	}

	return o
}

// queryBody runs what a JSONata state does. The result it hands to k has the
// state's Output, which nothing is applied to after it.
func (f *frame) queryBody(st *State, input any, k func(stateResult)) {
	s := newQueryScope(f, input)

	switch st.Type {
	case typePass, typeSucceed:
		result := input
		if st.HasResult {
			result = clone(st.Result)
		}

		out, err := s.finish(&f.hist, st.queries.assign, st.queries.output, result)
		k(stateResult{out: out, err: err})
	default:
		k(stateResult{err: f.newFailure(&f.hist, evExecutionFailed, statesRuntime,
			"JSONata "+st.Type+" states are not supported by this emulator.")})
	}
}

// errStopped is what an evaluation cut short by a stop returns. The execution
// has halted by then, so nothing takes it for a failure.
var errStopped = errors.New("the execution was stopped")

// evaluate runs q with bindings in the turn x is in. It gives up x.mu
// meanwhile, so that x can be read, and keeps the turn, so that nothing else
// of x runs. An expression that ran long uses up the turn's budget of states,
// which lets a waiting turn in after this state.
func (x *Execution) evaluate(q *query, bindings map[string]any) (any, error) {
	start := time.Now()

	out, err := func() (any, error) {
		x.mu.Unlock()
		defer x.mu.Lock()

		return q.compiled.Evaluate(x.queries.ctx, nil, bindings)
	}()

	x.steps += int(time.Since(start) / time.Millisecond)

	if req := x.queries.stop.Load(); req != nil {
		x.applyStop(req)

		return nil, errStopped
	}

	return out, err
}

// queryScope is what the expressions of the JSONata state a frame is in read:
// $states and the variables. The values are handed to the engine only when an
// expression names them, and kept for the next one that does.
type queryScope struct {
	f *frame
	// members are the values $states has at this point, and converted those
	// the engine has seen.
	members   map[statesMembers]any
	converted map[statesMembers]any
}

// newQueryScope is the scope of a state entered with input.
func newQueryScope(f *frame, input any) *queryScope {
	return &queryScope{f: f, members: map[statesMembers]any{statesInput: input}, converted: map[statesMembers]any{}}
}

// states is $states with the members want names that the state has here.
func (s *queryScope) states(want statesMembers) *jsonata.Object {
	o := jsonata.NewObject()

	for _, m := range statesNames {
		if want&m.member == 0 {
			continue
		}

		if m.member == statesContext {
			// The context object changes as the state goes on.
			o.Set(m.name, s.f.x.queries.context(s.f.ctx))

			continue
		}

		v, ok := s.members[m.member]
		if !ok {
			continue
		}

		c, ok := s.converted[m.member]
		if !ok {
			c = toQuery(v)
			s.converted[m.member] = c
		}

		o.Set(m.name, c)
	}

	return o
}

// value is t with every expression evaluated. A failure is recorded in h.
func (s *queryScope) value(h *histCtx, t *queryTemplate) (any, error) {
	switch {
	case t.query != nil:
		return s.result(h, t.query)
	case t.object:
		o := NewObject()

		for i, k := range t.keys {
			v, err := s.value(h, t.parts[i])
			if err != nil {
				return nil, err
			}

			o.Set(k, v)
		}

		return o, nil
	case t.parts != nil:
		items := make([]any, len(t.parts))

		for i := range t.parts {
			v, err := s.value(h, t.parts[i])
			if err != nil {
				return nil, err
			}

			items[i] = v
		}

		return items, nil
	default:
		return clone(t.literal), nil
	}
}

// result is the result of q. An expression that fails, finds nothing or gives
// a value JSON has no form for fails the state with
// States.QueryEvaluationError, recorded in h.
func (s *queryScope) result(h *histCtx, q *query) (any, error) {
	const threw = "threw an error during evaluation. "

	if q.err != nil {
		return nil, s.f.queryFailure(h, q, threw+queryProblem(q.err))
	}

	bindings := make(map[string]any, len(q.names)+1)

	for _, name := range q.names {
		if v, ok := s.f.vars.query(name); ok {
			bindings[name] = v
		}
	}

	if q.states != 0 {
		bindings["states"] = s.states(q.states)
	}

	v, err := s.f.x.evaluate(q, bindings)

	switch {
	case errors.Is(err, errStopped):
		return nil, err
	case err != nil:
		return nil, s.f.queryFailure(h, q, threw+queryProblem(err))
	case v == nil:
		return nil, s.f.queryFailure(h, q, "returned nothing (undefined).")
	}

	out, ok := fromQuery(v)
	if !ok {
		return nil, s.f.queryFailure(h, q, "returned an unsupported result type.")
	}

	return out, nil
}

// queryProblem is err as the cause of a failure gives it: JSONata's code and
// message, or AWS's words for an expression that hit a limit.
func queryProblem(err error) string {
	e, ok := errors.AsType[*jsonata.Error](err)
	if !ok {
		return err.Error()
	}

	switch e.Code {
	case "D1011":
		return "Stack overflow error"
	case "D1012":
		return "Expression evaluation timeout"
	case "D2015", "D2017":
		return "Expression evaluation memory limit exceeded"
	default:
		return e.Error()
	}
}

// finish evaluates the assign and output templates, sets the variables and
// returns the output, orElse when output is nil. Both read the variables as
// they were when the state was entered.
func (s *queryScope) finish(h *histCtx, assign, output *queryTemplate, orElse any) (any, error) {
	var bindings []binding

	if assign != nil {
		v, err := s.value(h, assign)
		if err != nil {
			return nil, err
		}

		if o, ok := v.(*Object); ok {
			for _, k := range o.Keys() {
				bindings = append(bindings, binding{name: k, value: o.Value(k)})
			}
		}
	}

	out := orElse

	if output != nil {
		v, err := s.value(h, output)
		if err != nil {
			return nil, err
		}

		out = v
	}

	return out, s.f.vars.set(bindings)
}

// queryFailure is the failure of q, which problem describes, recorded in h.
func (f *frame) queryFailure(h *histCtx, q *query, problem string) error {
	return f.evaluationFailure(h, q.field, "The JSONata expression '"+q.text+"' specified for the field '"+q.field+
		"' "+problem)
}

// evaluationFailure is a States.QueryEvaluationError of the field of the state
// f is at, "" for none, with its EvaluationFailed event recorded in h.
func (f *frame) evaluationFailure(h *histCtx, field, problem string) *Failure {
	entered, before := f.x.enteredEvent(h.source, f.next)

	fl := &Failure{
		Event: evEvaluationFailed, Name: new(statesQueryEvalError), Cause: new(problem), States: true,
		state: f.next, source: entered, recorded: true,
	}
	if field != "" {
		fl.Location = new(field)
	}

	// The cause names the state and its event wherever it goes from here.
	fl.Cause, fl.verbatim = fl.decorated(), true

	// AWS links the event of a state that has recorded nothing yet to what its
	// entered event follows.
	source := h.source
	if source == entered {
		h.source = before
	}

	f.x.addEvent(h, evEvaluationFailed, fl.setEvent, false)

	if h.source == before {
		h.source = source
	}

	return fl
}

// enteredEvent finds the entered event of the state called name that the
// event id follows, and returns its id and the one it follows itself. It is
// id for both when there is none, as in a distributed Map item, whose events
// are left out.
func (x *Execution) enteredEvent(id int64, name string) (entered, before int64) {
	for at := id; at > 0 && at <= int64(len(x.events)); {
		ev := x.events[at-1]
		if d := ev.StateEnteredEventDetails; d != nil && *d.Name == name {
			return at, *ev.PreviousEventId
		}

		if *ev.PreviousEventId >= at {
			break
		}

		at = *ev.PreviousEventId
	}

	return id, id
}
