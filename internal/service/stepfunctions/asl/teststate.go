package asl

import (
	"context"
	"math"
	"slices"
	"strings"
	"time"
)

// TestState runs one state of a definition against an input, as the
// TestState API does: the interpreter runs a program of that state alone,
// records what each stage of the state produced, and stops where the state
// hands over, at its next state, at a Catch that took an error or at a Retry
// that would run it again.

// TestState statuses.
const (
	TestSucceeded   = "SUCCEEDED"
	TestFailed      = "FAILED"
	TestCaughtError = "CAUGHT_ERROR"
	TestRetriable   = "RETRIABLE"
)

// testStateName is the name a state tested without its machine has.
const testStateName = "StateName"

// TestMock is the answer a tested state is mocked with: Return, or the error
// and cause of Throw.
type TestMock struct {
	Return any
	Throw  bool
	Error  string
	Cause  string
}

// TestStateConfig describes one TestState run.
type TestStateConfig struct {
	// Program holds the state to test, State names it.
	Program *Program
	State   string
	// Single is set when the definition was the state alone.
	Single bool
	Host   Host
	Input  any
	// Variables are the variables the state starts with, nil for none.
	Variables *Object
	// Mock answers the state in place of its work, nil for none.
	Mock *TestMock
	// RetrierRetryCount is how many times the state has been retried.
	RetrierRetryCount int64
	// MapIterationFailureCount is how many iterations of a mocked Map failed.
	MapIterationFailureCount int64
	// Context replaces the members of the context object it names.
	Context *Object

	ARN, Name, RoleARN, MachineARN, MachineName string
	Start                                       time.Time
}

// TestStateResult is what a TestState run came to.
type TestStateResult struct {
	Status string
	// HasOutput is set when Output is part of the answer.
	HasOutput bool
	Output    any
	Error     *string
	Cause     *string
	Next      string
	// Data is the inspection data: each member's value as JSON text.
	Data *Object
}

// tsState is the TestState run an execution carries.
type tsState struct {
	cfg  *TestStateConfig
	data *Object
	// effectiveInput is the input of the state after its InputPath.
	effectiveInput any
	// jsonata is set when the state under test is written in JSONata.
	jsonata bool

	status    string
	output    any
	hasOutput bool
	errName   *string
	cause     *string
	next      string
	finished  bool

	catchIndex, retryIndex int64
	hasCatch, hasRetry     bool
	backoff                int64
	hasBackoff             bool
}

// jsonataState reports whether the state is written in JSONata.
func jsonataState(st *State) bool { return st.Language == JSONata }

// hasExpression reports whether a JSONata state holds an expression, a string
// of the form {% ... %}.
func hasExpression(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.HasPrefix(x, "{%") && strings.HasSuffix(strings.TrimSpace(x), "%}")
	case []any:
		return slices.ContainsFunc(x, hasExpression)
	case *Object:
		for _, k := range x.Keys() {
			// The states of a Map's processor or a Parallel's branches are
			// tested by name, not with the state that holds them.
			if slices.Contains(nestedPrograms, k) {
				continue
			}

			c, _ := x.Get(k)
			if hasExpression(c) {
				return true
			}
		}
	default:
	}

	return false
}

// nestedPrograms are the fields of a state that hold the states of other
// programs.
var nestedPrograms = []string{fieldBranches, fieldItemProcessor, fieldIterator}

// ParseState reads a state written alone, as TestState takes it without a
// state machine around it.
func ParseState(definition string) (*Program, error) {
	v, err := ParseJSON(definition)
	if err != nil {
		return nil, err
	}

	o, ok := v.(*Object)
	if !ok {
		return nil, errDefinition
	}

	st, err := readState(testStateName, o, JSONPath)
	if err != nil {
		return nil, err
	}

	p := &Program{StartAt: testStateName, States: map[string]*State{testStateName: st}, Order: []string{testStateName}}

	return p, nil
}

// StateOf is the state of the program the name gives, nil for none. A state
// inside a Map's processor or a Parallel's branch is found too.
func (p *Program) StateOf(name string) *State {
	if st := p.States[name]; st != nil {
		return st
	}

	for _, n := range p.Order {
		st := p.States[n]

		for _, b := range st.Branches {
			if found := b.StateOf(name); found != nil {
				return found
			}
		}

		if st.Processor != nil {
			if found := st.Processor.StateOf(name); found != nil {
				return found
			}
		}
	}

	return nil
}

// IsType reports whether st is of the type, one of Task, Pass, Wait, Choice,
// Succeed, Fail, Map or Parallel.
func (st *State) IsType(typ string) bool { return st.Type == typ }

// Names of the state types a TestState request cares for.
const (
	StateTypeTask     = typeTask
	StateTypeMap      = typeMap
	StateTypeParallel = typeParallel
	StateTypePass     = typePass
	StateTypeFail     = typeFail
	StateTypeSucceed  = typeSucceed
	StateTypeWait     = typeWait
)

// BranchCount is the number of branches of a Parallel state.
func (st *State) BranchCount() int { return len(st.Branches) }

// HasResultWriter reports whether a Map state writes its results to S3.
func (st *State) HasResultWriter() bool { return st.ResultWriter != nil }

// RunTestState runs the state and returns what came of it.
func RunTestState(ctx context.Context, cfg *TestStateConfig) *TestStateResult {
	st := cfg.Program.StateOf(cfg.State)

	ts := &tsState{cfg: cfg, data: NewObject()}

	prog := &Program{StartAt: st.Name, States: map[string]*State{st.Name: st}}

	if jsonataState(st) && hasExpression(st.raw) {
		return &TestStateResult{
			Status: TestFailed, Error: new(statesRuntime), Data: NewObject(),
			Cause: new("JSONata expressions are not supported by this emulator."),
		}
	}

	ec := Config{
		Program: prog, Host: cfg.Host, ARN: cfg.ARN, Name: cfg.Name, RoleARN: cfg.RoleARN,
		MachineARN: cfg.MachineARN, MachineName: cfg.MachineName, Input: cfg.Input, Start: cfg.Start,
	}

	// A function named by its ARN is invoked, whatever the request mocks.
	if m := cfg.Mock; m != nil && st.Type == typeTask && st.task.kind != resourceLambda {
		ec.Mock = NewMockCase(map[string][]MockResponse{
			st.Name: {{Return: m.Return, Throw: m.Throw, Error: m.Error, Cause: m.Cause}},
		})
	}

	x := newExecution(ec)
	x.ts = ts

	x.turn(x.begin)

	expired := make(chan struct{})
	cancel := cfg.Host.After(testStateTimeout, func() { close(expired) })

	defer cancel()

	select {
	case <-x.Done():
	case <-ctx.Done():
		x.Stop(nil, nil, cfg.Host.Now())
		<-x.Done()
	case <-expired:
		x.Stop(nil, nil, cfg.Host.Now())
		<-x.Done()
	}

	return ts.result(x)
}

// testStateTimeout is how long a tested state may run, LocalStack's five
// minutes.
const testStateTimeout = 5 * time.Minute

func (t *tsState) result(x *Execution) *TestStateResult {
	r := x.Result()

	out := &TestStateResult{Data: t.data}

	switch {
	case t.finished && t.status != "":
		out.Status, out.Output, out.HasOutput = t.status, t.output, t.hasOutput
		out.Error, out.Cause, out.Next = t.errName, t.cause, t.next
	case r.Status == StatusSucceeded:
		out.Status, out.Output, out.HasOutput = TestSucceeded, r.Output, true
	default:
		out.Status, out.Error, out.Cause = TestFailed, r.Error, r.Cause
	}

	if out.Status == TestFailed && r.Status == StatusTimedOut {
		out.Error, out.Cause = new("States.Timeout"), nil
	}

	t.finishData()

	return out
}

// finishData completes the inspection data the way the tested state's kind
// does.
func (t *tsState) finishData() {
	st := t.cfg.Program.StateOf(t.cfg.State)

	if t.cfg.Variables != nil && t.cfg.Variables.Len() > 0 {
		t.data.Set("variables", Spaced(t.cfg.Variables))
	}

	if t.hasCatch || t.hasRetry {
		d := NewObject()
		if t.hasCatch {
			d.Set("catchIndex", t.catchIndex)
		}

		if t.hasRetry {
			d.Set("retryIndex", t.retryIndex)
		}

		if t.hasBackoff {
			d.Set("retryBackoffIntervalSeconds", t.backoff)
		}

		t.data.Set("errorDetails", d)
	}

	if jsonataState(st) {
		return
	}

	switch st.Type {
	case typePass:
		t.fillPass(st)
	case typeFail, typeSucceed, typeChoice:
		if t.cfg.Single && !t.has("afterInputPath") {
			t.set("afterInputPath", t.effectiveInput)
		}
	case typeParallel:
		t.data.Delete("afterInputPath")
	case typeTask:
		if !t.has("afterParameters") {
			t.set("afterParameters", t.effectiveInput)
		}
	default:
	}
}

// fillPass adds the stages a Pass state that ends the machine does not
// record itself, as AWS's snapshots show them.
func (t *tsState) fillPass(st *State) {
	if st.Next != "" || !st.End {
		return
	}

	copyOf := func(from, to string) {
		if !t.has(to) {
			if v, ok := t.data.Get(from); ok {
				t.data.Set(to, v)
			}
		}
	}

	if st.HasResult {
		t.data.Delete("afterInputPath")
		t.data.Delete("afterParameters")

		if !t.has("afterResultSelector") {
			t.set("afterResultSelector", st.Result)
		}

		copyOf("afterResultSelector", "afterResultPath")

		return
	}

	if !t.has("afterInputPath") {
		t.set("afterInputPath", t.effectiveInput)
	}

	copyOf("afterInputPath", "afterParameters")
	copyOf("afterParameters", "afterResultSelector")
	copyOf("afterResultSelector", "afterResultPath")
}

// The methods below are the hooks of the interpreter. Each does nothing on a
// nil tsState, which is every execution that is not a TestState run.

// set records the stage of the state under key, as JSON text.
func (t *tsState) set(key string, v any) {
	if t == nil {
		return
	}

	// A JSONata state has no InputPath, Parameters, ResultSelector or
	// ResultPath to record.
	if t.jsonata && !slices.Contains([]string{"input", "afterArguments", "result"}, key) {
		return
	}

	t.data.Set(key, Spaced(v))
}

func (t *tsState) has(key string) bool {
	_, ok := t.data.Get(key)

	return ok
}

// prepare gives the root frame the variables of the request.
func (t *tsState) prepare(f *frame) {
	if t == nil || t.cfg.Variables == nil {
		return
	}

	for _, k := range t.cfg.Variables.Keys() {
		v, _ := t.cfg.Variables.Get(k)
		f.vars.inner.Set(k, clone(v))
	}
}

func isExecution(st *State) bool {
	return st.Type == typeTask || st.Type == typeMap || st.Type == typeParallel
}

// entered records the input of the state and what InputPath made of it.
func (t *tsState) entered(f *frame, st *State, input any) {
	if t == nil {
		return
	}

	t.effectiveInput = input
	t.jsonata = jsonataState(st)
	t.set("input", f.input)

	if st.InputPath.set || isExecution(st) {
		t.set("afterInputPath", input)
	}

	if t.cfg.Context == nil {
		return
	}

	// The context object is the one the request gives, as a whole.
	for _, k := range slices.Clone(f.ctx.Keys()) {
		f.ctx.Delete(k)
	}

	for _, k := range t.cfg.Context.Keys() {
		v, _ := t.cfg.Context.Get(k)
		f.ctx.Set(k, clone(v))
	}
}

// contextToken is the task token the request's context object gives, "" for
// none.
func (t *tsState) contextToken() string {
	if t == nil || t.cfg.Context == nil {
		return ""
	}

	task, _ := t.cfg.Context.Get("Task")
	o, _ := task.(*Object)

	if o == nil {
		return ""
	}

	tok, _ := o.Get("Token")
	s, _ := tok.(string)

	return s
}

// caught records the Catch that took the failure.
func (t *tsState) caught(index int64, errOut *Object) {
	if t == nil {
		return
	}

	t.hasCatch, t.catchIndex = true, index

	e, _ := errOut.Get("Error")
	c, _ := errOut.Get("Cause")

	t.errName, t.cause = textPtr(e), textPtr(c)
}

func textPtr(v any) *string {
	s, ok := v.(string)
	if !ok {
		return nil
	}

	return &s
}

// beforeRetry sets the retrier that takes the failure to the attempt the
// request says the state is at.
func (t *tsState) beforeRetry(f *frame, st *State, fl *Failure) {
	if t == nil {
		return
	}

	for i, r := range st.Retry {
		if !fl.matches(r.errors) {
			continue
		}

		t.hasRetry, t.retryIndex = true, int64(i)

		if t.cfg.RetrierRetryCount > 0 {
			f.retries[r] = &retryState{attempt: t.cfg.RetrierRetryCount - 1, multiplier: 1}
		}

		return
	}

	// LocalStack tries each retrier in turn, and the last one it tried is the
	// one it names.
	if len(st.Retry) > 0 {
		t.hasRetry, t.retryIndex = true, int64(len(st.Retry)-1)
	}
}

// retriable ends the run at a retry the state would make, and reports whether
// it did.
func (t *tsState) retriable(st *State, fl *Failure) bool {
	if t == nil {
		return false
	}

	for i, r := range st.Retry {
		if fl.matches(r.errors) {
			t.hasRetry, t.retryIndex = true, int64(i)
			t.backoff = int64(float64(r.interval) * math.Pow(r.backoff, float64(t.cfg.RetrierRetryCount)))
			t.hasBackoff = true

			break
		}
	}

	out := fl.errorOutput()
	e, _ := out.Get("Error")
	c, _ := out.Get("Cause")

	t.finished, t.status = true, TestRetriable
	t.errName, t.cause = textPtr(e), textPtr(c)

	return true
}

// capture ends the run when the tested state has handed over.
func (t *tsState) capture(f *frame, st *State, r stateResult) {
	if t == nil {
		return
	}

	if t.finished {
		f.status = frameEnded

		return
	}

	if isExecution(st) && !r.caught {
		t.set("afterResultPath", r.out)
	}

	t.finished, t.status, t.output, t.hasOutput = true, TestSucceeded, f.input, true

	switch {
	case r.caught:
		t.status, t.next = TestCaughtError, r.next
	case st.Type == typeSucceed || st.End:
	default:
		t.next = f.next
	}

	f.status = frameEnded
}

// mocks reports whether the request answers the Map or Parallel state st.
func (t *tsState) mocks(st *State) bool {
	return t != nil && t.cfg.Mock != nil && (st.Type == typeMap || st.Type == typeParallel)
}

// answer is the mocked answer of a state.
func (t *tsState) answer() (any, error) {
	m := t.cfg.Mock
	if m.Throw {
		return nil, &Failure{
			Event: evTaskFailed, Name: new(m.Error), Cause: new(m.Cause), States: strings.HasPrefix(m.Error, "States."),
		}
	}

	return clone(m.Return), nil
}

// mocked is the answer of a mocked Map or Parallel state. A Map reads what it
// would read first, and a request that says more iterations failed than it
// tolerates fails it when it has a Retry or a Catch to take that.
func (t *tsState) mocked(f *frame, st *State, input any) (any, error) {
	if st.Type == typeMap && !t.jsonata {
		count, err := t.mapInspection(f, st, input)
		if err != nil {
			return nil, err
		}

		if failed := t.cfg.MapIterationFailureCount; failed > count && (len(st.Retry) > 0 || len(st.Catch) > 0) {
			return nil, &Failure{
				Event: evTaskFailed, Name: new(statesExceedTolerance), Cause: new(exceedToleranceCause), States: true,
			}
		}
	}

	return t.answer()
}

// WrapState is a state machine of the one state of definition, to check it
// with Validate.
func WrapState(definition string) string {
	return `{"StartAt":"` + testStateName + `","States":{"` + testStateName + `":` + definition + `}}`
}

// StateName is the name of the state a request tests: the one it names, or
// the state it gives alone.
func StateName(named *string) string {
	if named == nil {
		return testStateName
	}

	return *named
}

// hasMock reports whether the request carries a mock.
func (t *tsState) hasMock() bool { return t != nil && t.cfg.Mock != nil }

// givesState reports whether the request's context object gives the State
// member, which the run leaves as it is.
func (t *tsState) givesState() bool {
	if t == nil || t.cfg.Context == nil {
		return false
	}

	_, ok := t.cfg.Context.Get("State")

	return ok
}

// literalOutput is r with the Output of a JSONata state as the state's output:
// a literal here, as RunTestState refuses one that holds an expression.
func (t *tsState) literalOutput(st *State, r stateResult) stateResult {
	if t == nil || r.caught || st.Language != JSONata {
		return r
	}

	if out, ok := st.raw.Get("Output"); ok {
		r.out = clone(out)
	}

	return r
}

// mapInspection records what a mocked Map state read: its items, its
// concurrency and the failures it tolerates, and returns the count it
// tolerates.
func (t *tsState) mapInspection(f *frame, st *State, input any) (int64, error) {
	if st.ItemsPath.set {
		items, err := f.mapItems(st, &f.hist, input)
		if err != nil {
			return 0, err
		}

		t.set("afterItemsPath", items)
	}

	maxConcurrency, err := f.maxConcurrency(st, &f.hist, input)
	if err != nil {
		return 0, err
	}

	t.data.Set("maxConcurrency", maxConcurrency)

	count, percentage, err := f.tolerance(st, &f.hist, input)
	if err != nil {
		return 0, err
	}

	if st.tolerance.hasCount {
		t.data.Set("toleratedFailureCount", count)
	}

	if st.tolerance.hasPercentage {
		t.data.Set("toleratedFailurePercentage", percentage)
	}

	return count, nil
}
