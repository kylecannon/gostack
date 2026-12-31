package asl

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kylecannon/gostack/internal/jsonata"
)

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

// errStopped is what an evaluation cut short by a stop returns. The execution
// has halted by then, so nothing takes it for a failure.
var errStopped = errors.New("the execution was stopped")

// evaluate runs q with bindings in the turn x is in. It gives up x.mu
// meanwhile, so that x can be read, and keeps the turn, so that nothing else
// of x runs. The time expressions take uses up the turn's budget of states,
// which lets a waiting turn in after this state.
func (x *Execution) evaluate(q *query, bindings map[string]any) (any, error) {
	start := time.Now()

	out, err := func() (any, error) {
		x.mu.Unlock()
		defer x.mu.Lock()

		return q.compiled.Evaluate(x.queries.ctx, nil, bindings)
	}()

	// A step for each millisecond of all evaluations: most take less.
	x.evaluated += time.Since(start)
	x.steps += int(x.evaluated / time.Millisecond)
	x.evaluated %= time.Millisecond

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
	// ctx is the context object, that of f outside a Map state's items.
	ctx *Object
	// members are the values $states has at this point, and converted those
	// the engine has seen.
	members   map[statesMembers]any
	converted map[statesMembers]any
}

// newQueryScope is the scope of a state entered with input.
func newQueryScope(f *frame, input any) *queryScope {
	return &queryScope{
		f: f, ctx: f.ctx, members: map[statesMembers]any{statesInput: input}, converted: map[statesMembers]any{},
	}
}

// within is s with ctx as the context object. The values the engine has seen
// are those of s, so that the items of a Map share the input.
func (s *queryScope) within(ctx *Object) *queryScope {
	c := *s
	c.ctx = ctx

	return &c
}

// input is the input of the state.
func (s *queryScope) input() any { return s.members[statesInput] }

// with is s with v as the member m of $states, which it has besides the input
// and the context object.
func (s *queryScope) with(m statesMembers, v any) *queryScope {
	c := newQueryScope(s.f, s.input())
	c.members[m] = v

	if input, ok := s.converted[statesInput]; ok {
		c.converted[statesInput] = input
	}

	return c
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
			o.Set(m.name, s.f.x.queries.context(s.ctx))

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

// value is t, the whole value of a field, with every expression evaluated. A
// failure is recorded in h.
func (s *queryScope) value(h *histCtx, t *queryTemplate) (any, error) {
	return s.fill(h, t, &resultReader{left: maxResultBytes})
}

// payload is value for the field t whose value a task, the branches of a
// Parallel or an item of a Map takes as its input, which AWS holds to 256 KiB
// as it does the output of a state. A Map makes one for each item and keeps it,
// in the history or in a batch, so at the cap of value many items would hold
// gigabytes.
func (s *queryScope) payload(h *histCtx, field string, t *queryTemplate) (any, error) {
	v, err := s.value(h, t)
	if err != nil {
		return nil, err
	}

	if spacedLen(Compact(v)) > maxStateBytes {
		over := &sizeLimitError{what: "the field '" + field + "'", limit: maxStateBytes}

		return nil, s.f.newFailure(h, evTaskFailed, statesDataLimit, over.Error())
	}

	return v, nil
}

// fill is value for the part t of a field, whose results r reads.
func (s *queryScope) fill(h *histCtx, t *queryTemplate, r *resultReader) (any, error) {
	switch {
	case t.query != nil:
		return s.result(h, t.query, r)
	case t.object:
		o := NewObject()

		for i, k := range t.keys {
			v, err := s.fill(h, t.parts[i], r)
			if err != nil {
				return nil, err
			}

			o.Set(k, v)
		}

		return o, nil
	case t.parts != nil:
		items := make([]any, len(t.parts))

		for i := range t.parts {
			v, err := s.fill(h, t.parts[i], r)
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

// How the cause of a failure goes on for an expression that failed, and AWS's
// words for one that made too much.
const (
	queryThrew       = "threw an error during evaluation. "
	queryMemoryLimit = "Expression evaluation memory limit exceeded"
)

// result is the result of q, which r reads. An expression that fails, finds
// nothing, gives a value JSON has no form for or passes what r has left fails
// the state with States.QueryEvaluationError, recorded in h.
func (s *queryScope) result(h *histCtx, q *query, r *resultReader) (any, error) {
	if q.err != nil {
		return nil, s.f.queryFailure(h, q, queryThrew+queryProblem(q.err))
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
		return nil, s.f.queryFailure(h, q, queryThrew+queryProblem(err))
	case v == nil:
		return nil, s.f.queryFailure(h, q, "returned nothing (undefined).")
	}

	out, problem := r.read(v)
	if problem != "" {
		return nil, s.f.queryFailure(h, q, problem)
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
		return queryMemoryLimit
	default:
		return e.Error()
	}
}

// The JSON types a field's value may have to be, as typeName names them.
const (
	queryBoolean = "boolean"
	queryNumber  = "number"
	queryString  = "string"
	queryArray   = "array"
)

// typed is the value of the field t, which must be of the type want.
func (s *queryScope) typed(h *histCtx, t *queryTemplate, want string) (any, error) {
	var (
		v   any
		err error
	)

	// A single value goes into an event whole. The items of a Map do not.
	if t.query != nil && want != queryArray {
		v, err = s.payload(h, t.query.field, t)
	} else {
		v, err = s.value(h, t)
	}

	if err != nil {
		return nil, err
	}

	got := typeName(v)

	switch {
	case got == want:
		return v, nil
	case t.query == nil:
		return nil, valueError("Expected a value of type '" + want + "', got '" + quote(pyStr(v)) + "' instead.")
	default:
		return nil, s.f.queryFailure(h, t.query, "returned an unexpected result type. Expected '"+want+"', but was '"+
			got+"' for value: "+quote(Compact(v)))
	}
}

// quote is text as the cause of a failure quotes it: cut at the size of a
// state's output, so that a failure caught in a loop does not fill the history.
func quote(text string) string {
	if len(text) <= maxStateBytes {
		return text
	}

	return strings.ToValidUTF8(text[:maxStateBytes], "") + "..."
}

// number is the value of the field t, which must be a number from low to high.
// want is what the field takes, as a failure names it.
func (s *queryScope) number(h *histCtx, t *queryTemplate, low, high float64, want string) (float64, error) {
	v, err := s.typed(h, t, queryNumber)
	if err != nil {
		return 0, err
	}

	n, _ := toFloat(v)

	switch {
	case n >= low && n <= high:
		return n, nil
	case t.query == nil:
		return 0, valueError("Expected " + want + ", got '" + pyStr(v) + "' instead.")
	default:
		// AWS documents the error, and no snapshot shows its words.
		return 0, s.f.queryFailure(h, t.query, "returned a value that is out of range. Expected "+want+", but was: "+
			Compact(v))
	}
}

// count is the value of the field t, a number from 0 up without its fraction,
// or 0 when the state does not have the field.
func (s *queryScope) count(h *histCtx, t *queryTemplate) (int64, error) {
	if t == nil {
		return 0, nil
	}

	n, err := s.number(h, t, 0, math.MaxFloat64, "a non-negative integer")

	return int64(min(n, maxExact)), err
}

// positive is the value of the field t, a number from 1 up without its
// fraction, or 0 when the state does not have the field.
func (s *queryScope) positive(h *histCtx, t *queryTemplate) (int64, error) {
	if t == nil {
		return 0, nil
	}

	n, err := s.number(h, t, 1, math.MaxFloat64, "a positive integer")

	return int64(min(n, maxExact)), err
}

// optionalText is the string the field t gives, nil when the state does not
// have it.
func (s *queryScope) optionalText(h *histCtx, t *queryTemplate) (*string, error) {
	if t == nil {
		return nil, nil //nolint:nilnil // no such field, and that is not an error
	}

	v, err := s.typed(h, t, queryString)
	if err != nil {
		return nil, err
	}

	text, _ := v.(string)

	return &text, nil
}

// finish evaluates the Assign and Output of q, sets the variables and returns
// the output, orElse when q has no Output. Both read the variables as they
// were when the state was entered.
func (s *queryScope) finish(h *histCtx, q queryFields, orElse any) (any, error) {
	var bindings []binding

	if t := q[fieldAssign]; t != nil {
		v, err := s.value(h, t)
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

	if t := q[fieldOutput]; t != nil {
		v, err := s.value(h, t)
		if err != nil {
			return nil, err
		}

		out = v
	}

	return out, s.f.setVariables(bindings)
}

// queryFailure is the failure of q, which problem describes, recorded in h.
func (f *frame) queryFailure(h *histCtx, q *query, problem string) error {
	return f.evaluationFailure(h, f.failureFollows(h), q.field, "The JSONata expression '"+q.text+
		"' specified for the field '"+q.field+"' "+problem)
}

// failureFollows is the event that the failure of an expression follows: the
// one h is at, or what the entered event of the state follows, as AWS has it,
// when the state has recorded nothing since.
func (f *frame) failureFollows(h *histCtx) int64 {
	if entered, before := f.x.enteredEvent(h.source, f.next); entered == h.source {
		return before
	}

	return h.source
}

// evaluationFailure is a States.QueryEvaluationError of the field of the state
// f is at, "" for none, with its EvaluationFailed event recorded in h after
// the event follows.
func (f *frame) evaluationFailure(h *histCtx, follows int64, field, problem string) *Failure {
	entered, _ := f.x.enteredEvent(h.source, f.next)

	fl := &Failure{
		Event: evEvaluationFailed, Name: new(statesQueryEvalError), Cause: new(problem), States: true,
		state: f.next, source: entered, recorded: true,
	}
	if field != "" {
		fl.Location = new(field)
	}

	// The cause names the state and its event wherever it goes from here.
	fl.Cause, fl.verbatim = fl.decorated(), true

	at := *h
	at.source = follows
	f.x.addEvent(&at, evEvaluationFailed, fl.setEvent, false)

	// An event that was left out changes nothing.
	if at.last != h.last {
		*h = at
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

// queryBody runs what a JSONata state does. The result it hands to k has the
// state's Output, which nothing is applied to after it.
func (x *Execution) queryBody(f *frame, st *State, input any, k func(stateResult)) {
	s := newQueryScope(f, input)
	f.query = s

	switch st.Type {
	case typePass, typeSucceed:
		result := input
		if st.HasResult {
			result = clone(st.Result)
		}

		out, err := s.finish(&f.hist, st.queries, result)
		k(stateResult{out: out, err: err})
	case typeFail:
		k(stateResult{err: s.fail(st)})
	case typeChoice:
		k(s.choice(st))
	case typeWait:
		x.wait(f, st, input, k)
	case typeTask, typeParallel, typeMap:
		x.execution(f, st, input, k)
	default:
		k(stateResult{err: unknownType(st)})
	}
}

// fail is the failure a Fail state raises.
func (s *queryScope) fail(st *State) error {
	h := &s.f.hist

	name, err := s.optionalText(h, st.queries[fieldErrorName])
	if err != nil {
		return err
	}

	cause, err := s.optionalText(h, st.queries[fieldCause])
	if err != nil {
		return err
	}

	fl := &Failure{Event: evTaskFailed, Name: name, Cause: cause, state: s.f.next, source: h.source}
	if name != nil && *name == "" {
		fl.Name = nil
	}

	return fl
}

// choice is the outcome of the first rule of a Choice state whose Condition
// holds, or of its Default.
func (s *queryScope) choice(st *State) stateResult {
	h := &s.f.hist

	for _, rule := range st.Choices {
		condition := rule.queries[fieldCondition]
		if condition == nil {
			return stateResult{err: valueError("A choice rule of state '" + st.Name + "' has no Condition.")}
		}

		v, err := s.typed(h, condition, queryBoolean)
		if err != nil {
			return stateResult{err: err}
		}

		if holds, _ := v.(bool); holds {
			out, err := s.finish(h, rule.queries, s.input())

			return stateResult{out: out, next: rule.next, err: err}
		}
	}

	if st.Default == "" {
		return stateResult{err: noChoiceError(st)}
	}

	out, err := s.finish(h, st.queries, s.input())

	return stateResult{out: out, next: st.Default, err: err}
}

// waitSeconds is how long the Wait state st waits.
func (s *queryScope) waitSeconds(st *State) (int64, error) {
	h := &s.f.hist

	if t := st.queries[fieldSeconds]; t != nil {
		return s.count(h, t)
	}

	text, err := s.optionalText(h, st.queries[fieldTimestamp])
	if err != nil || text == nil {
		return 0, err
	}

	at, ok := waitUntil(*text)
	if !ok {
		return 0, s.f.evaluationFailure(h, h.source, fieldTimestamp,
			"The Timestamp field cannot be parsed as an ISO-8601 extended offset date-time format string: "+*text)
	}

	return int64(at.Sub(s.f.x.host.Now()) / time.Second), nil
}

// timeouts are the timeout and heartbeat of one attempt of the Task state st,
// evaluated after the event h is at.
func (s *queryScope) timeouts(h *histCtx, st *State) (taskTimeouts, error) {
	timeout, heartbeat := st.queries[fieldTimeoutSeconds], st.queries[fieldHeartbeatSeconds]
	to := taskTimeouts{timeout: defaultTaskTimeout}

	var err error

	switch {
	case timeout != nil:
		to.timeout, err = s.positive(h, timeout)
		to.shown = timeout.query != nil || to.timeout != defaultTaskTimeout
	case heartbeat != nil:
		to.timeout = heartbeatTimeout
	default:
	}

	if err == nil {
		to.heartbeat, err = s.positive(h, heartbeat)
	}

	return to, err
}

// items is the array the Map state st iterates: its Items, or its input when
// it has none.
func (s *queryScope) items(h *histCtx, st *State) ([]any, error) {
	v := s.input()

	if t := st.queries[fieldItems]; t != nil {
		var err error

		v, err = s.typed(h, t, queryArray)
		if err != nil {
			return nil, err
		}
	}

	items, ok := v.([]any)
	if !ok {
		return nil, s.f.evaluationFailure(h, s.f.failureFollows(h), "",
			"Map state input must be an array but was: "+Compact(v))
	}

	return items, nil
}

// tolerance is the tolerated failure count and percentage of the Map state st.
func (s *queryScope) tolerance(h *histCtx, st *State) (int64, float64, error) {
	const all = 100

	count, err := s.count(h, st.queries[fieldToleratedCount])
	if err != nil {
		return 0, 0, err
	}

	t := st.queries[fieldToleratedPercentage]
	if t == nil {
		return count, 0, nil
	}

	percentage, err := s.number(h, t, 0, all, "a number between 0 and 100")

	return count, percentage, err
}
