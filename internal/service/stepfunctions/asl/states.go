package asl

import (
	"errors"
	"math"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// stateResult is what the body of a state ends with: its output before
// OutputPath, a Catch's output, or an error.
type stateResult struct {
	out    any
	caught bool
	next   string
	err    error
}

// maxStateBytes is the size a state's output stays under.
const maxStateBytes = 256 * 1024

// evalState runs the state f is at and reports whether it parked.
func (x *Execution) evalState(f *frame) bool {
	st := f.prog.States[f.next]
	if st == nil {
		f.fail(runtimeFailure(&pyError{kind: "ValueError", msg: "No such state None."}))

		return false
	}

	x.steps++
	f.retries = nil

	x.enter(f, st)

	input, err := f.stateInput(st)
	if err != nil {
		f.fail(f.commonFailure(&f.hist, err, "InputPath"))

		return false
	}

	x.ts.entered(f, st, input)

	var (
		res    stateResult
		called bool
		inside = true
	)

	x.body(f, st, input, func(r stateResult) {
		if inside {
			res, called = r, true

			return
		}

		x.endState(f, st, r)
		x.resume(f)
	})

	inside = false

	if !called {
		return true
	}

	x.endState(f, st, res)

	return false
}

// enter records that f enters st. A state the run before a redrive had entered
// is in the history already.
func (x *Execution) enter(f *frame, st *State) {
	if f.resumed {
		f.resumed = false
		f.ctx.Set("State", obj("EnteredTime", isoNow(x.events[f.at-1].Timestamp.UTC()), "Name", st.Name))

		return
	}

	entered, _ := stateEvents(st.Type)
	x.addEvent(&f.hist, entered, enteredDetails(st.Name, f.input), false)
	f.ctx.Set("State", obj("EnteredTime", isoNow(x.host.Now()), "Name", st.Name))

	if !f.hist.mute {
		f.at = f.hist.last
	}
}

func isoNow(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000") + "+00:00"
}

// stateInput applies InputPath to the input of the state.
func (f *frame) stateInput(st *State) (any, error) {
	expr, ok := st.InputPath.expression()
	if !ok {
		return NewObject(), nil
	}

	if expr == "$" {
		return f.input, nil
	}

	v, err := f.scope(f.input).sample(expr)
	if err != nil {
		return nil, f.invalidPath(err)
	}

	return v, nil
}

// invalidPath is the failure of an InputPath or OutputPath that found
// nothing, or err as it is.
func (f *frame) invalidPath(err error) error {
	np, ok := errors.AsType[*noPathError](err)
	if !ok {
		return err
	}

	// Python's p[2:]: the path without its "$.".
	rest := ""
	if len(np.path) > len("$.") {
		rest = np.path[len("$."):]
	}

	return f.taskFailure(&f.hist, "Invalid path '"+np.path+"' : No results for path: $['"+rest+"']")
}

// scope is what an expression of f reads, with input as $.
func (f *frame) scope(input any) *scope {
	return &scope{input: input, ctx: f.ctx, vars: f.vars}
}

// body runs what a state of the given type does.
func (x *Execution) body(f *frame, st *State, input any, k func(stateResult)) {
	if st.queries != nil {
		x.queryBody(f, st, input, k)

		return
	}

	switch st.Type {
	case typePass:
		out, err := f.pass(st, input)
		k(stateResult{out: out, err: err})
	case typeSucceed:
		k(stateResult{out: input})
	case typeFail:
		k(stateResult{err: f.failState(st, input)})
	case typeChoice:
		f.choice(st, input, k)
	case typeWait:
		x.wait(f, st, input, k)
	case typeTask, typeParallel, typeMap:
		x.execution(f, st, input, k)
	default:
		k(stateResult{err: unknownType(st)})
	}
}

func unknownType(st *State) error { return valueError("Unknown state type '" + st.Type + "'.") }

// stateOutput applies OutputPath to r, which a Catch's output passes by.
func (f *frame) stateOutput(st *State, r stateResult) (any, error) {
	if r.caught {
		return r.out, nil
	}

	expr, ok := st.OutputPath.expression()

	switch {
	case !ok:
		return NewObject(), nil
	case expr != "$":
		v, err := f.scope(r.out).sample(expr)
		if err != nil {
			return nil, f.invalidPath(err)
		}

		return v, nil
	default:
		return r.out, nil
	}
}

// endState applies OutputPath, picks the next state and records the exited
// event.
func (x *Execution) endState(f *frame, st *State, r stateResult) {
	if errors.Is(r.err, errStopped) {
		return
	}

	if r.err != nil {
		f.fail(f.commonFailure(&f.hist, r.err, ""))

		return
	}

	if !f.running() {
		return
	}

	output, err := f.stateOutput(st, r)
	if err != nil {
		f.fail(f.commonFailure(&f.hist, err, "OutputPath"))

		return
	}

	text := Compact(output)

	if spacedLen(text) >= maxStateBytes {
		fl := f.newFailure(&f.hist, evTaskFailed, statesDataLimit,
			"The state/task '"+st.Name+"' returned a result with a size exceeding the maximum number of bytes "+
				"service limit.")
		fl.States = true
		f.fail(fl)

		return
	}

	// Not before: a state that fails keeps its input, which a redrive needs.
	f.input = output

	switch {
	case st.Type == typeChoice || r.caught:
		f.next = r.next
	case st.Type == typeSucceed || st.End:
		f.status = frameEnded
	default:
		f.next = st.Next
	}

	if _, exited := stateEvents(st.Type); exited != "" {
		assigned := f.vars.assigned()
		x.addEvent(&f.hist, exited, exitedDetails(st.Name, text, assigned), false)
		f.exited(assigned)
	}

	x.ts.capture(f, st, r)
}

// newFailure is a failure raised in the state f is at, following the event h
// is at.
func (f *frame) newFailure(h *histCtx, event, errName, cause string) *Failure {
	return &Failure{
		Event: event, Name: new(errName), Cause: new(cause), States: strings.HasPrefix(errName, "States."),
		state: f.next, source: f.follows(h),
	}
}

// taskFailure is a TaskFailed failure with error States.Runtime.
func (f *frame) taskFailure(h *histCtx, cause string) *Failure {
	return f.newFailure(h, evTaskFailed, statesRuntime, cause)
}

func runtimeFailure(err error) *Failure {
	kind, msg := pyException(err)

	return &Failure{
		Event: evExecutionFailed, Name: new(statesRuntime), Cause: new(kind + "(" + msg + ")"),
		States: true, runtime: true,
	}
}

// commonFailure is the failure an error of a state's evaluation outside a
// retry loop ends the program with. field names the field an expression that
// names none was evaluated for.
func (f *frame) commonFailure(h *histCtx, err error, field string) *Failure {
	if fl, ok := errors.AsType[*Failure](err); ok {
		return fl
	}

	fl := f.pathFailure(h, err, field)
	if fl != nil {
		return fl
	}

	return runtimeFailure(err)
}

// pathFailure is the failure of a path that found nothing, naming the field
// it was evaluated for, or nil when err is something else.
func (f *frame) pathFailure(h *histCtx, err error, field string) *Failure {
	if fe, ok := errors.AsType[*fieldError](err); ok {
		field = fe.field
	}

	if cp, ok := errors.AsType[*contextPathError](err); ok {
		return f.taskFailure(h, "The JSONPath '"+cp.path+"' specified for the field '"+field+
			"' could not be found in the input '"+Spaced(cp.ctx)+"'")
	}

	if np, ok := errors.AsType[*noPathError](err); ok {
		return f.taskFailure(h, "The JSONPath '"+np.path+"' specified for the field '"+field+
			"' could not be found in the input '"+Spaced(np.data)+"'")
	}

	return nil
}

// retryFailure is LocalStack's ExecutionState._from_error: the failure an
// error inside a retry loop is handled as, and whether it was raised as one.
func (f *frame) retryFailure(h *histCtx, err error) (*Failure, bool) {
	if fl, ok := errors.AsType[*Failure](err); ok {
		return fl, true
	}

	if _, ok := errors.AsType[*contextPathError](err); ok {
		return f.pathFailure(h, err, ""), true
	}

	_, msg := pyException(err)

	return f.taskFailure(h, msg), false
}

// resultPath places result into the raw input of the state as ResultPath
// says.
func (f *frame) resultPath(st *State, result any) any {
	expr, ok := st.ResultPath.expression()

	switch {
	case !ok:
		return f.input
	case expr == "$":
		return result
	default:
		out, err := updateOrCreate(expr, clone(f.input), clone(result))
		if err != nil {
			return result
		}

		return out
	}
}

// assign evaluates an Assign object with $ as input and sets the variables.
func (f *frame) assign(a *Object, input any) error {
	if a == nil {
		return nil
	}

	bindings, err := f.scope(input).assign(a)
	if err != nil {
		return err
	}

	return f.setVariables(bindings)
}

func (f *frame) pass(st *State, input any) (any, error) {
	v := input

	if st.Parameters != nil {
		p, err := f.scope(input).template(st.Parameters)
		if err != nil {
			return nil, err
		}

		v = p

		if st.Parameters != nil {
			f.x.ts.set("afterParameters", p)
		}
	}

	if st.HasResult {
		v = clone(st.Result)
		f.x.ts.set("result", v)
	}

	err := f.assign(st.Assign, v)
	if err != nil {
		return nil, err
	}

	out := f.resultPath(st, v)
	if st.ResultPath.set {
		f.x.ts.set("afterResultPath", out)
	}

	return out, nil
}

func (f *frame) failState(st *State, input any) error {
	fl := &Failure{Event: evTaskFailed, state: f.next, source: f.hist.source}
	s := f.scope(input)

	name, ok, err := s.text(st.Error, st.ErrorPath, "ErrorPath")
	if err != nil {
		return err
	}

	if ok && name != "" {
		fl.Name = &name
	}

	cause, ok, err := s.text(st.Cause, st.CausePath, "CausePath")
	if err != nil {
		return err
	}

	if ok {
		fl.Cause = &cause
	}

	return fl
}

// text is a Fail state's error or cause: the literal, or the value its path
// finds as text. ok is false when the state names neither.
func (s *scope) text(lit, path *string, field string) (string, bool, error) {
	switch {
	case lit != nil:
		return *lit, true, nil
	case path != nil:
		v, err := s.sample(*path)
		if err != nil {
			return "", false, &fieldError{field: field, err: err}
		}

		text, ok := v.(string)
		if !ok {
			text = Spaced(v)
		}

		return text, true, nil
	default:
		return "", false, nil
	}
}

func (f *frame) choice(st *State, input any, k func(stateResult)) {
	s := f.scope(input)

	for _, rule := range st.Choices {
		ok, err := s.evalRule(rule)
		if err != nil {
			k(stateResult{err: &fieldError{field: "ComparisonFuncValue", err: err}})

			return
		}

		if ok {
			err = f.assign(rule.assign, input)
			k(stateResult{out: input, next: rule.next, err: err})

			return
		}
	}

	if st.Default == "" {
		k(stateResult{err: noChoiceError(st)})

		return
	}

	err := f.assign(st.Assign, input)
	k(stateResult{out: input, next: st.Default, err: err})
}

// noChoiceError is the error of a Choice state without a Default when none of
// its rules holds.
func noChoiceError(st *State) error {
	return &pyError{kind: "RuntimeError", msg: "('No branching option reached in state %s', '" + st.Name + "')"}
}

var waitTimestamp = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z$`)

func (x *Execution) wait(f *frame, st *State, input any, k func(stateResult)) {
	var (
		seconds int64
		err     error
	)

	if st.queries != nil {
		seconds, err = f.query.waitSeconds(st)
	} else {
		seconds, err = x.waitSeconds(f, st, input)
	}

	if err != nil {
		k(stateResult{err: err})

		return
	}

	after := func() {
		if !f.running() {
			k(stateResult{out: input})

			return
		}

		if st.queries != nil {
			out, err := f.query.finish(&f.hist, st.queries, input)
			k(stateResult{out: out, err: err})

			return
		}

		err := f.assign(st.Assign, input)
		k(stateResult{out: input, err: err})
	}

	if seconds <= 0 || x.ts != nil {
		after()

		return
	}

	x.park(f, secondsDuration(seconds), after)
}

func (x *Execution) waitSeconds(f *frame, st *State, input any) (int64, error) {
	s := f.scope(input)
	runtime := func(cause string) error {
		return f.newFailure(&f.hist, evExecutionFailed, statesRuntime, cause)
	}

	switch {
	case st.Seconds != nil:
		return *st.Seconds, nil
	case st.SecondsPath != "":
		v, err := s.sample(st.SecondsPath)
		if np, ok := errors.AsType[*noPathError](err); ok {
			return 0, runtime("The SecondsPath parameter does not reference an input value: " + np.path)
		}

		if err != nil {
			return 0, err
		}

		n, ok := v.(int64)

		switch {
		case !ok:
			return 0, runtime("The SecondsPath parameter cannot be parsed as a long value: " + st.SecondsPath +
				" == " + pyStr(v))
		case n < 0:
			return 0, runtime("The SecondsPath parameter references a negative value: " + st.SecondsPath +
				" == " + pyStr(v))
		}

		return n, nil
	case st.Timestamp != "" || st.TimestampPath != "":
		literal, field, text := st.Timestamp, "Timestamp", st.Timestamp

		if st.TimestampPath != "" {
			literal, field = st.TimestampPath, "TimestampPath"

			v, err := s.sample(st.TimestampPath)
			if err != nil {
				return 0, &fieldError{field: field, err: err}
			}

			text, _ = v.(string)
			if _, ok := v.(string); !ok {
				text = pyStr(v)
			}
		}

		at, ok := waitUntil(text)
		if !ok {
			return 0, runtime("The " + field + " parameter does not reference a valid ISO-8601 extended offset " +
				"date-time format string: " + literal + " == " + text)
		}

		return int64(at.Sub(x.host.Now()) / time.Second), nil
	}

	return 0, nil
}

// waitUntil reads a Wait state's timestamp as LocalStack does: to the second,
// in UTC.
func waitUntil(text string) (time.Time, bool) {
	if !waitTimestamp.MatchString(text) {
		return time.Time{}, false
	}

	whole := text
	if before, _, ok := strings.Cut(text, "."); ok {
		whole = before + "Z"
	}

	return parseTimestamp(whole)
}

// Execution states: Task, Parallel and Map, which retry and catch.

// execution runs a Task, Parallel or Map state: attempts until one succeeds,
// a Catch takes the failure or the retries run out.
func (x *Execution) execution(f *frame, st *State, input any, k func(stateResult)) {
	retryCount := int64(0)
	f.retries = map[*retrier]*retryState{}

	if st.Type == typeTask {
		k = x.enterTask(f, st, k)
	}

	setRetryCount := func() {
		if s, ok := f.ctx.Get("State"); ok && !x.ts.givesState() {
			if so, ok := s.(*Object); ok {
				so.Set("RetryCount", retryCount)
			}
		}
	}
	setRetryCount()

	attemptInput := input

	if st.Type == typeParallel && st.Parameters != nil {
		p, err := f.scope(input).template(st.Parameters)
		if err != nil {
			k(stateResult{err: err})

			return
		}

		attemptInput = p
	}

	var attempt func()

	attempt = func() {
		tf := f.hist.child()

		x.attempt(f, st, &tf, clone(attemptInput), func(result any, err error) {
			f.hist.integrate(tf)

			if !f.running() {
				k(stateResult{out: input})

				return
			}

			if err == nil {
				out, aerr := f.afterExecution(st, result)
				if aerr == nil || errors.Is(aerr, errStopped) {
					k(stateResult{out: out, err: aerr})

					return
				}

				err = aerr
			}

			x.handleFailure(f, st, err, &retryCount, setRetryCount, attempt, k)
		})
	}

	attempt()
}

// afterExecution applies Assign, ResultSelector and ResultPath to the result
// of an attempt, or the Assign and Output of a JSONata state.
func (f *frame) afterExecution(st *State, result any) (any, error) {
	if st.Type == typeTask {
		f.x.ts.set("result", result)
	}

	if st.queries != nil {
		return f.query.with(statesResult, result).finish(&f.hist, st.queries, result)
	}

	err := f.assign(st.Assign, result)
	if err != nil {
		return nil, err
	}

	if st.ResultSelector != nil {
		v, err := f.scope(result).template(st.ResultSelector)
		if err != nil {
			return nil, err
		}

		result = v
	}

	f.x.ts.set("afterResultSelector", result)

	return f.resultPath(st, result), nil
}

// handleFailure runs the Retry and Catch of a state for a failed attempt.
func (x *Execution) handleFailure(f *frame, st *State, err error, retryCount *int64, setRetryCount func(),
	attempt func(), k func(stateResult),
) {
	if u, ok := errors.AsType[*uncaughtError](err); ok {
		k(stateResult{err: u.fl})

		return
	}

	fl, isEvent := f.retryFailure(&f.hist, err)
	// Here too, as a stop may find the state waiting to try again.
	f.spoil(fl)

	if st.Type == typeParallel && !isEvent {
		k(stateResult{err: err})

		return
	}

	if st.Type == typeTask && !fl.recorded {
		x.addEvent(&f.hist, fl.Event, fl.setEvent, false)
	}

	x.ts.beforeRetry(f, st, fl)

	if delay, ok := f.retry(st, fl); ok {
		if x.ts.retriable(st, fl) {
			k(stateResult{out: f.input})

			return
		}

		*retryCount++
		setRetryCount()

		// A stop or a timeout wakes the retry early: the state ends there.
		next := func() {
			if !f.running() || f.historyFull() {
				k(stateResult{out: f.input})

				return
			}

			attempt()
		}

		if delay <= 0 {
			// A retry that does not wait counts as a step, so a run of them
			// still lets others in.
			x.steps++
			x.schedule(next)

			return
		}

		x.park(f, delay, next)

		return
	}

	x.stateFailed(f, st, fl, isEvent)
	k(f.catch(st, fl))
}

// stateFailed records the failed event of a Parallel or Map state whose
// retries are spent.
//
//nolint:revive // flag-parameter: whether the failure was raised as an event, which LocalStack records apart.
func (x *Execution) stateFailed(f *frame, st *State, fl *Failure, isEvent bool) {
	switch {
	case st.Type == typeParallel:
		x.addEvent(&f.hist, "ParallelStateFailed", nil, false)
	case st.Type != typeMap || fl.Event == evExecutionFailed:
	default:
		if isEvent && fl.Event == evEvaluationFailed && !fl.recorded {
			x.addEvent(&f.hist, fl.Event, fl.setEvent, false)
		}

		x.addEvent(&f.hist, "MapStateFailed", nil, false)
	}
}

// catch is the result of the first catcher of st that takes fl, or fl when
// none does.
func (f *frame) catch(st *State, fl *Failure) stateResult {
	for i, c := range st.Catch {
		if !fl.matches(c.errors) {
			continue
		}

		errOut := fl.errorOutput()
		f.x.ts.caught(int64(i), errOut)

		if st.queries != nil {
			out, err := f.query.with(statesErrorOutput, errOut).finish(&f.hist, c.queries, errOut)

			return stateResult{out: out, caught: true, next: c.next, err: err}
		}

		err := f.assign(c.assign, errOut)
		if err != nil {
			return stateResult{err: err}
		}

		out := any(errOut)

		expr, ok := c.resultPath.expression()

		switch {
		case !ok:
			out = f.input
		case expr != "$":
			v, uerr := updateOrCreate(expr, clone(f.input), errOut)
			if uerr == nil {
				out = v
			}
		default:
		}

		return stateResult{out: out, caught: true, next: c.next}
	}

	return stateResult{err: fl}
}

// retry reports whether a retrier of st takes fl, and the delay before the
// next attempt.
func (f *frame) retry(st *State, fl *Failure) (time.Duration, bool) {
	for _, r := range st.Retry {
		if !fl.matches(r.errors) {
			continue
		}

		s := f.retries[r]
		if s == nil {
			s = &retryState{attempt: -1, multiplier: 1}
			f.retries[r] = s
		}

		s.attempt++
		if s.attempt >= r.maxAttempts {
			return 0, false
		}

		interval := float64(r.interval) * s.multiplier
		s.multiplier *= r.backoff
		interval = min(interval, float64(r.maxDelay))

		if r.jitter {
			interval *= randFloat()
		}

		if interval >= float64(math.MaxInt64/int64(time.Second)) {
			return math.MaxInt64, true
		}

		return time.Duration(interval * float64(time.Second)), true
	}

	return 0, false
}

// attempt runs one attempt of an execution state in the frame history tf,
// and calls done with its result.
func (x *Execution) attempt(f *frame, st *State, tf *histCtx, input any, done func(any, error)) {
	if t := st.queries[fieldArguments]; t != nil && st.Type == typeParallel {
		v, err := f.query.payload(tf, fieldArguments, t)
		if err != nil {
			done(nil, err)

			return
		}

		input = v
	}

	if x.ts.mocks(st) {
		done(x.ts.mocked(f, st, input))

		return
	}

	switch st.Type {
	case typeTask:
		x.task(f, st, tf, input, done)
	case typeParallel:
		x.parallel(f, st, tf, input, done)
	case typeMap:
		x.mapState(f, st, tf, input, done)
	default:
	}
}

func (x *Execution) parallel(f *frame, st *State, tf *histCtx, input any, done func(any, error)) {
	branches, results, err := f.branches(st, tf, input)
	if err != nil {
		done(nil, err)

		return
	}

	p, pending := f.progress, 0

	for _, b := range branches {
		if b != nil {
			pending++
		}
	}

	failed := false

	onEnd := func(i int, b *frame) {
		if failed {
			return
		}

		p.ended(i, b)

		if b.status == frameFailed {
			failed = true

			done(nil, branchFailure(tf, branches, b, st.Name))

			return
		}

		pending--
		if pending == 0 {
			done(x.branchResults(tf, branches, results), nil)
		}
	}

	if pending == 0 {
		done(x.branchResults(tf, branches, results), nil)

		return
	}

	for i, b := range branches {
		if failed {
			break
		}

		if b == nil {
			continue
		}

		if left := p.open(i, b); left != nil {
			b.restore(left)
		}

		x.run(b, func() { onEnd(i, b) })
	}
}

// branches starts an attempt of a Parallel state, or goes on with the one from
// before a redrive. It returns a frame for each branch that has to run, nil for
// one that has succeeded, and the outputs of those.
func (f *frame) branches(st *State, tf *histCtx, input any) (branches []*frame, results []any, err error) {
	n := len(st.Branches)

	if !f.goesOn(n) {
		f.x.addEvent(tf, "ParallelStateStarted", nil, false)
		f.progress = f.newProgress(n, n)
	}

	branches, results = make([]*frame, n), make([]any, n)

	for i, b := range st.Branches {
		if !f.progress.has(i) {
			branches[i] = f.child(b, tf, clone(input))

			continue
		}

		results[i], err = f.x.outputOf(f.progress, i)
		if err != nil {
			return nil, nil, err
		}
	}

	return branches, results, nil
}

// branchResults takes back the history of every branch of a Parallel state
// that has ended, records ParallelStateSucceeded unless a halt of the execution
// cut them short, and returns results with their outputs added to those it has.
func (x *Execution) branchResults(tf *histCtx, branches []*frame, results []any) []any {
	for i, b := range branches {
		if b != nil {
			tf.integrate(b.hist)
			results[i] = b.input
		}
	}

	if x.halt == haltNone {
		x.addEvent(tf, "ParallelStateSucceeded", nil, true)
	}

	return results
}

// branchFailure cancels the branches of a Parallel state the failed branch
// leaves running and is the state's failure.
func branchFailure(tf *histCtx, branches []*frame, failed *frame, state string) error {
	for _, o := range branches {
		if o == nil {
			continue
		}

		if o != failed {
			o.cancel()
		}

		tf.integrate(o.hist)
	}

	return customFailure(evExecutionFailed, failed, state, tf.source)
}

// customFailure is the failure of a Parallel branch or Map iteration that
// failed with job's error, following the event source, LocalStack's
// CustomErrorName: a name in the States family is itself an error. The failure
// of an expression in a JSONata state passes through as it is, as AWS has it:
// its cause names the state inside.
func customFailure(event string, job *frame, state string, source int64) error {
	if job.queryFailed {
		return &Failure{
			Event: event, Name: job.errName, Cause: job.cause, States: true, state: state, source: source, verbatim: true,
		}
	}

	if job.errName != nil && strings.HasPrefix(*job.errName, "States.") {
		return valueError("Custom Error Names MUST NOT begin with the prefix 'States.', got '" + *job.errName + "'.")
	}

	return &Failure{Event: event, Name: job.errName, Cause: job.cause, state: state, source: source}
}

// randFloat is a uniform draw from [0, 1), for a retrier's full jitter.
var randFloat = rand.Float64

// itoa formats n for messages.
func itoa(n int64) string { return strconv.FormatInt(n, 10) }
