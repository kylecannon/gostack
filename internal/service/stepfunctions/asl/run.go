package asl

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
)

// Execution statuses.
const (
	StatusRunning   = "RUNNING"
	StatusSucceeded = "SUCCEEDED"
	StatusFailed    = "FAILED"
	StatusAborted   = "ABORTED"
	StatusTimedOut  = "TIMED_OUT"
)

// Host is what an execution needs from the service that runs it.
type Host interface {
	// Now is the current time.
	Now() time.Time
	// After calls fn once d has passed, on a goroutine of its own, unless the
	// returned function is called first.
	After(d time.Duration, fn func()) (cancel func())
	// Call makes the API call of a Task state's service integration and
	// returns the answer. It runs on a goroutine of its own, outside the
	// execution's lock; ctx ends when the execution no longer waits for it.
	// An error the service answered with is a *ServiceError.
	Call(ctx context.Context, call *ServiceCall) (any, error)
	// Normalize is out, the answer of call or a mock of it, as LocalStack's
	// _normalise_response leaves it: the members of the action's output
	// renamed to Step Functions' casing. It serves the integrations whose
	// answers Call leaves as botocore parses them, and is called under the
	// execution's lock, so it must not call back into the execution.
	Normalize(call *ServiceCall, out any) any
	// Register makes c's task token answer SendTaskSuccess, SendTaskFailure
	// and SendTaskHeartbeat until the returned function is called. It is
	// called under the execution's lock, so it must not call back into the
	// execution.
	Register(c *Callback) (unregister func())
	// Schedule hands t to the pollers of the activity t.ARN names, until the
	// returned function is called. ok is false when there is no such
	// activity. It is called under the execution's lock, as Register is.
	Schedule(t *ActivityTask) (cancel func(), ok bool)
	// S3 calls the S3 API action of a Map state's ItemReader or ResultWriter,
	// getObject, listObjectsV2 or putObject, with its parameters. It returns
	// the object's body as a string, the Contents of the listing, or nil.
	S3(action string, parameters any) (any, error)
}

// ServiceCall is an API call a Task state makes: the action of a service, in
// a region, with the parameters as the service integration reads them.
// Service is the integration's service, "aws-sdk:<service>" for an aws-sdk
// one, and Action the action as the resource spells it.
type ServiceCall struct {
	Service    string
	Action     string
	Region     string
	Parameters any
	// Role is the role ARN of the state's Credentials, "" for none: the call
	// is made in its account.
	Role string
}

// ServiceError is an error a service answered a call with, botocore's
// ClientError.
type ServiceError struct {
	Code      string
	Message   string
	Status    int
	RequestID string
	// HostID is the answer's x-amz-id-2, botocore's HostId; "" for none.
	HostID string
	// Exception is the class botocore raises for the code, the name of the
	// service's exception shape that has it; "" for a plain ClientError.
	Exception string
	// Service is the service's serviceId without its spaces, "" when the
	// call's integration does not name it.
	Service string
}

func (e *ServiceError) Error() string {
	return "An error occurred (" + e.Code + "): " + e.Message
}

// Config describes an execution to start.
type Config struct {
	Program     *Program
	Host        Host
	ARN         string
	Name        string
	RoleARN     string
	MachineARN  string
	MachineName string
	Input       any
	Start       time.Time
	// Mock is the SFN_MOCK_CONFIG test case the execution runs with, nil for
	// none: the Task states it names answer with its responses instead of
	// calling their resource.
	Mock *MockCase
	// OnEvents receives the events the execution records, in order, outside
	// the execution's lock.
	OnEvents func([]*sfnapi.HistoryEvent)
	// OnEnd runs once when the execution stops running, outside its lock.
	OnEnd func()
	// Redrivable is set for an execution that Redrive may go on with. One that
	// fails, times out or is stopped then keeps what that takes.
	Redrivable bool
}

// halt is why an execution stopped before its program did.
type halt uint8

const (
	haltNone halt = iota
	haltStopped
	haltTimedOut
	// haltHistoryFull is an execution whose history reached historyLimit.
	haltHistoryFull
)

// historyLimit is the most events an execution's history holds, AWS's quota:
// the event that would pass it ends the execution as failed. A distributed
// Map item, whose events the history leaves out, has a limit of its own.
const historyLimit = 25_000

// historyFullCause is the cause an execution that reached historyLimit fails
// with.
const historyFullCause = "The execution reached the maximum number of history events (25000)."

// stepBudget is how many states one turn of an execution runs before it lets
// the next queued work, a stop or a read of its state, in.
const stepBudget = 64

// Execution is one run of a state machine. Its program runs as queued work
// under its lock: a turn runs until every frame has parked on a timer, a
// child frame or a task, and no goroutine is left behind while it waits.
//
// An Execution fills an allocation size class of 512 bytes and a frame one of
// 208. Fields that took both into the next class made 16 small executions side
// by side 8% slower: each P caches a span per class, and the heap collects more.
type Execution struct {
	cfg  Config
	host Host

	// queries is what the JSONata states of the program need, nil when it has
	// none.
	queries *queryRun

	// mu guards every field below. A turn holds it, but for the time an
	// expression of a JSONata state runs.
	mu     sync.Mutex
	queue  []func()
	events []*sfnapi.HistoryEvent
	steps  int
	// evaluated is the time expressions ran that steps does not count yet,
	// under a millisecond.
	evaluated time.Duration
	// root is the frame of the state machine, nil once the execution has
	// ended.
	root     *frame
	stopErr  *string
	stopWhy  *string
	stopDate time.Time
	timers   map[*timer]struct{}
	timeout  func()
	mapRuns  []*MapRun
	// going are the distributed Map states whose map run has not ended, by the
	// run's ARN, nil before the first.
	going map[string]*mapRun
	// mockCalls counts the calls of each state Mock answered.
	mockCalls map[string]int
	// region is the execution's region, which a Task resource that names
	// none calls in.
	region string
	// opened counts the Map items whose frames were opened.
	opened int
	// ts is the TestState run the execution is, nil for any other.
	ts *tsState

	status   string
	output   any
	errName  *string
	cause    *string
	halt     halt
	finished bool
	// closing is set while end records the event the execution ends with,
	// the one event historyLimit leaves room for.
	closing bool
	done    chan struct{}

	// redrive is what the run knows of redrives, nil until there is something:
	// in the first run of an execution, until it ends short of its program.
	redrive *redriveState

	logMu   sync.Mutex
	logged  int
	endOnce sync.Once
}

// timer is a parked continuation.
type timer struct {
	cancel func()
	fn     func()
	owner  *frame
}

// Start begins an execution on a goroutine of its own, which ends once the
// execution parks or stops.
func Start(cfg Config) *Execution {
	x := newExecution(cfg)

	go x.turn(x.begin)

	return x
}

// StartSync runs an execution on the calling goroutine until it parks, and
// returns it. Done is closed once it has stopped.
func StartSync(cfg Config) *Execution {
	x := newExecution(cfg)
	x.turn(x.begin)

	return x
}

func newExecution(cfg Config) *Execution {
	x := &Execution{
		cfg:       cfg,
		host:      cfg.Host,
		status:    StatusRunning,
		timers:    map[*timer]struct{}{},
		mockCalls: map[string]int{},
		done:      make(chan struct{}),
	}

	if parts := strings.Split(cfg.ARN, ":"); len(parts) > arnRegion {
		x.region = parts[arnRegion]
	}

	if cfg.Program.UsesJSONata {
		x.queries = newQueryRun()
	}

	return x
}

// Done is closed when the execution has stopped running.
func (x *Execution) Done() <-chan struct{} { return x.done }

// Result is what an execution has come to.
type Result struct {
	Status   string
	Output   any
	Error    *string
	Cause    *string
	StopDate time.Time
	// Events is how many events the history has.
	Events int
	// Redrives is how many times the execution was redriven, and RedriveDate
	// when it was last.
	Redrives    int
	RedriveDate time.Time
}

// Result returns the status of the execution and, once it has stopped, its
// output or error.
func (x *Execution) Result() Result {
	x.mu.Lock()
	defer x.mu.Unlock()

	r := Result{
		Status: x.status, Output: x.output, Error: x.errName, Cause: x.cause, StopDate: x.stopDate,
		Events: len(x.events),
	}

	if x.redrive != nil {
		r.Redrives, r.RedriveDate = x.redrive.count, x.redrive.date
	}

	return r
}

// Stop aborts a running execution with the error and cause given, and
// reports whether it was running.
func (x *Execution) Stop(errName, cause *string, at time.Time) bool {
	req := &stopRequest{err: errName, cause: cause, at: at}
	x.queries.interrupt(req)
	x.turn(func() { x.applyStop(req) })

	return req.applied
}

// stopRequest is a call of Stop. applied is whether it stopped the execution,
// written in a turn before the one Stop waits for ends.
type stopRequest struct {
	err, cause *string
	at         time.Time
	applied    bool
}

// applyStop halts a running execution as req asks.
func (x *Execution) applyStop(req *stopRequest) {
	if x.finished || x.halt != haltNone {
		return
	}

	req.applied = true
	x.halt = haltStopped
	x.stopErr, x.stopWhy = req.err, req.cause
	x.stopDate = req.at
	x.wakeAll()
}

// lockTurn waits for the turn before to end. Without JSONata states mu alone
// keeps turns apart; an expression gives mu up while it runs.
func (x *Execution) lockTurn() {
	if x.queries != nil {
		x.queries.turn.Lock()
	}

	x.mu.Lock()
}

func (x *Execution) unlockTurn() {
	x.mu.Unlock()

	if x.queries != nil {
		x.queries.turn.Unlock()
	}
}

// turn runs fn and then the queued work under the lock, a budget of states
// at a time, then delivers the events recorded.
func (x *Execution) turn(fn func()) {
	x.lockTurn()
	x.steps = 0
	x.contain(fn)

	for len(x.queue) > 0 && !x.finished {
		next := x.queue[0]
		x.queue[0] = nil
		x.queue = x.queue[1:]

		if x.steps >= stepBudget {
			x.unlockTurn()
			x.deliver()
			x.lockTurn()
			x.steps = 0
		}

		x.contain(next)
	}

	// Work queued for frames of an execution that has ended never runs.
	x.queue = nil
	finished := x.finished
	x.unlockTurn()
	x.deliver()

	if finished {
		x.endOnce.Do(func() {
			if x.cfg.OnEnd != nil {
				x.cfg.OnEnd()
			}

			close(x.done)
		})
	}
}

// contain runs fn and ends the execution as failed when fn panics, so that a
// fault of the interpreter fails one execution and never the process: a turn
// may run on a timer's goroutine, where nothing else recovers.
func (x *Execution) contain(fn func()) {
	defer func() {
		r := recover()
		if r == nil || x.finished {
			return
		}

		x.queue = nil

		if x.root == nil {
			x.root = &frame{x: x, vars: newVarStore(nil)}
		}

		x.root.fail(&Failure{
			Event: evExecutionFailed, Name: new(statesRuntime), Cause: new(fmt.Sprint("internal error: ", r)),
			States: true, runtime: true,
		})
		x.end()
	}()

	fn()
}

// deliver hands the events not yet delivered to OnEvents.
func (x *Execution) deliver() {
	if x.cfg.OnEvents == nil {
		return
	}

	x.logMu.Lock()
	defer x.logMu.Unlock()

	x.mu.Lock()
	fresh := slices.Clone(x.events[x.logged:])
	x.logged = len(x.events)
	x.mu.Unlock()

	if len(fresh) > 0 {
		x.cfg.OnEvents(fresh)
	}
}

// schedule queues fn to run in this turn, unless the execution has ended.
func (x *Execution) schedule(fn func()) {
	if x.finished {
		return
	}

	x.queue = append(x.queue, fn)
}

// park runs fn once d has passed, or at once when the execution halts. It
// returns the timer so that a frame cancelled before then can drop it.
func (x *Execution) park(f *frame, d time.Duration, fn func()) {
	t := &timer{fn: fn, owner: f}
	x.timers[t] = struct{}{}

	if x.halt != haltNone {
		x.wake(t)

		return
	}

	t.cancel = x.host.After(d, func() {
		x.turn(func() {
			if _, ok := x.timers[t]; ok {
				delete(x.timers, t)
				t.fn()
			}
		})
	})
}

func (x *Execution) wake(t *timer) {
	delete(x.timers, t)

	if t.cancel != nil {
		t.cancel()
	}

	x.schedule(t.fn)
}

// wakeAll runs every parked continuation now: the execution has halted.
func (x *Execution) wakeAll() {
	for t := range x.timers {
		x.wake(t)
	}

	x.stopTimeout()
}

// open makes the root frame, at the start of the program.
func (x *Execution) open() *frame {
	cfg := x.cfg
	f := &frame{
		x:    x,
		prog: cfg.Program,
		next: cfg.Program.StartAt,
		vars: newVarStore(nil),
	}

	f.input = clone(cfg.Input)
	execution := obj(
		"Id", cfg.ARN, "Input", clone(cfg.Input), "Name", cfg.Name, "RoleArn", cfg.RoleARN,
		"StartTime", contextTime(cfg.Start),
	)

	if x.redrive != nil {
		execution.Set("RedriveCount", int64(x.redrive.count))
		execution.Set("RedriveTime", contextTime(x.redrive.date))
	}

	f.ctx = obj("Execution", execution, "StateMachine", obj("Id", cfg.MachineARN, "Name", cfg.MachineName))
	x.root = f
	f.onDone = x.end

	return f
}

// contextTime is t as the Execution member of the context object writes it.
func contextTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000") + "Z" }

// begin records ExecutionStarted and runs the program.
func (x *Execution) begin() {
	cfg := x.cfg
	f := x.open()
	x.ts.prepare(f)

	x.addEvent(&f.hist, "ExecutionStarted", func(ev *sfnapi.HistoryEvent) {
		ev.ExecutionStartedEventDetails = &sfnapi.ExecutionStartedEventDetails{
			Input: new(Spaced(cfg.Input)), InputDetails: untruncated(), RoleArn: new(cfg.RoleARN),
		}
	}, true)

	x.startTimeout()
	x.resume(f)
}

// stopTimeout stops the timer of TimeoutSeconds, when it runs.
func (x *Execution) stopTimeout() {
	if x.timeout != nil {
		x.timeout()
		x.timeout = nil
	}
}

// startTimeout times the program out after its TimeoutSeconds.
func (x *Execution) startTimeout() {
	seconds := x.cfg.Program.Timeout
	if seconds <= 0 {
		return
	}

	x.timeout = x.host.After(secondsDuration(seconds), func() {
		x.turn(func() {
			if x.finished || x.halt != haltNone {
				return
			}

			x.halt = haltTimedOut
			x.timeout = nil
			x.wakeAll()
		})
	})
}

// secondsDuration is n seconds, or the longest duration there is when n
// seconds would overflow it.
func secondsDuration(n int64) time.Duration {
	if n > math.MaxInt64/int64(time.Second) {
		return math.MaxInt64
	}

	return time.Duration(n) * time.Second
}

// end records the event an execution ends with.
func (x *Execution) end() {
	f := x.root

	x.stopTimeout()

	now := x.host.Now()
	x.closing = true

	switch {
	case x.halt == haltHistoryFull:
		x.addEvent(&f.hist, evExecutionFailed, func(ev *sfnapi.HistoryEvent) {
			ev.ExecutionFailedEventDetails = &sfnapi.ExecutionFailedEventDetails{
				Error: new(statesRuntime), Cause: new(historyFullCause),
			}
		}, false)
		x.status, x.errName, x.cause, x.stopDate = StatusFailed, new(statesRuntime), new(historyFullCause), now
	case x.halt == haltStopped:
		f.hist.source = 0
		x.addEvent(&f.hist, "ExecutionAborted", func(ev *sfnapi.HistoryEvent) {
			ev.ExecutionAbortedEventDetails = &sfnapi.ExecutionAbortedEventDetails{Error: x.stopErr, Cause: x.stopWhy}
		}, false)
		x.status, x.errName, x.cause = StatusAborted, x.stopErr, x.stopWhy
	case x.halt == haltTimedOut:
		x.addEvent(&f.hist, "ExecutionTimedOut", func(ev *sfnapi.HistoryEvent) {
			ev.ExecutionTimedOutEventDetails = &sfnapi.ExecutionTimedOutEventDetails{}
		}, false)
		x.status, x.stopDate = StatusTimedOut, now
	case f.status == frameFailed:
		x.addEvent(&f.hist, evExecutionFailed, func(ev *sfnapi.HistoryEvent) {
			ev.ExecutionFailedEventDetails = &sfnapi.ExecutionFailedEventDetails{Error: f.errName, Cause: f.cause}
		}, false)
		x.status, x.errName, x.cause, x.stopDate = StatusFailed, f.errName, f.cause, now
	default:
		x.addEvent(&f.hist, "ExecutionSucceeded", func(ev *sfnapi.HistoryEvent) {
			ev.ExecutionSucceededEventDetails = &sfnapi.ExecutionSucceededEventDetails{
				Output: new(Compact(f.input)), OutputDetails: untruncated(),
			}
		}, false)
		x.status, x.output, x.stopDate = StatusSucceeded, f.input, now
	}

	for t := range x.timers {
		if t.cancel != nil {
			t.cancel()
		}

		delete(x.timers, t)
	}

	x.endMapRuns(now)
	x.finished = true

	x.keep(f)

	// The service keeps an execution that has ended to describe it: the frames
	// go, with their variables and what the engine converted.
	x.root = nil

	if x.queries != nil {
		x.queries.cancel()
		clear(x.queries.constant)
	}
}

// endMapRuns ends the map runs still running as the execution ends: a run
// whose Map state was cancelled never ends itself. Their Map states go, as the
// frames do.
func (x *Execution) endMapRuns(now time.Time) {
	x.going = nil

	for _, r := range x.mapRuns {
		if r.Status != MapRunRunning {
			continue
		}

		status := MapRunFailed
		if x.halt == haltStopped {
			status = MapRunAborted
		}

		r.stopped(status, now)
	}
}

// frameStatus is where a frame's program is.
type frameStatus uint8

const (
	frameRunning frameStatus = iota
	frameEnded
	frameFailed
)

// frame is LocalStack's Environment frame: a program running with its own
// event history context, input and variables. The root frame runs the state
// machine, and Parallel branches and Map iterations run in frames of their
// own.
type frame struct {
	x      *Execution
	parent *frame
	prog   *Program
	next   string
	hist   histCtx
	vars   *varStore
	input  any
	ctx    *Object

	errName *string
	cause   *string

	// at is the event that holds input as text: the entered event of the state
	// the frame is in, or the exited event of the state it left. It is 0 before
	// the first, and in a distributed Map item, whose events are left out.
	at int64
	// progress is how far the Parallel or inline Map state the frame is in has
	// come, nil in any other state.
	progress *progress

	status frameStatus
	// place is where the frame is as to the state next names.
	place     place
	cancelled bool
	// queryFailed is set when a failed expression of a JSONata state, here or
	// in a frame under this one, ended the program.
	queryFailed bool
	// resumed is set after a redrive while the frame is at a state the run
	// before had entered, which is not entered again.
	resumed bool
	// parked is set once the frame has waited, so that its end is reported
	// through onDone rather than to the caller that drove it.
	parked   bool
	onDone   func()
	children []*frame
	// onCancel runs when f is cancelled, for the distributed Map state f is
	// in, whose run ends with it.
	onCancel func()

	// task is the task token of the Task state the frame is in, nil when the
	// state waits for none.
	task *Callback

	// query is what the expressions of the JSONata state the frame is in read.
	query *queryScope

	// retries counts the attempts and keeps the backoff of each retrier of
	// the state the frame is in.
	retries map[*retrier]*retryState
}

type retryState struct {
	attempt    int64
	multiplier float64
}

// running reports whether f's program goes on.
func (f *frame) running() bool {
	return f.status == frameRunning && !f.cancelled && f.x.halt == haltNone
}

// historyFull ends f as failed when the events of the distributed Map item it
// runs in have reached historyLimit, and reports whether it did.
func (f *frame) historyFull() bool {
	if b := f.hist.budget; b == nil || b.used < historyLimit {
		return false
	}

	f.fail(&Failure{Event: evExecutionFailed, Name: new(statesRuntime), Cause: new(historyFullCause), States: true})

	return true
}

// fail ends f's program with the error and cause fl gives.
func (f *frame) fail(fl *Failure) {
	f.status = frameFailed
	f.errName, f.cause = fl.executionDetails()
	f.queryFailed = fl.verbatim
	f.spoil(fl)
}

// child opens a frame for prog under f, starting from the history context h,
// with a variable scope of its own.
func (f *frame) child(prog *Program, h *histCtx, input any) *frame {
	c := &frame{x: f.x, parent: f, prog: prog, hist: h.child(), vars: newVarStore(f.vars), input: input}
	if prog != nil {
		c.next = prog.StartAt
	}

	c.ctx = obj("Execution", f.ctx.Value("Execution"), "StateMachine", f.ctx.Value("StateMachine"))
	if t, ok := f.ctx.Get("Task"); ok {
		c.ctx.Set("Task", t)
	}

	if s, ok := f.ctx.Get("State"); ok {
		c.ctx.Set("State", clone(s))
	}

	f.children = append(f.children, c)

	return c
}

// cancel ends f and the frames under it without another event: the state
// that opened them has moved on.
func (f *frame) cancel() {
	f.cancelled = true
	f.onDone = nil
	f.vars.release()

	if f.onCancel != nil {
		f.onCancel()
	}

	for t := range f.x.timers {
		if t.owner == f {
			if t.cancel != nil {
				t.cancel()
			}

			delete(f.x.timers, t)
		}
	}

	for _, c := range f.children {
		c.cancel()
	}
}

// drive runs f's program until it parks or ends. It reports whether the
// program ended; when it parked, onDone runs once it ends.
func (x *Execution) drive(f *frame) bool {
	for f.running() {
		if f.historyFull() {
			return true
		}

		if x.steps >= stepBudget {
			f.parked = true
			x.schedule(func() { x.resume(f) })

			return false
		}

		if x.evalState(f) {
			f.parked = true

			return false
		}
	}

	return true
}

// resume drives f on and reports its end through onDone.
func (x *Execution) resume(f *frame) {
	if f.cancelled {
		return
	}

	if x.drive(f) && f.onDone != nil {
		done := f.onDone
		f.onDone = nil
		done()
	}
}

// run drives f, and calls done once its program has ended: before returning
// when it never parks.
func (x *Execution) run(f *frame, done func()) {
	f.onDone = func() {
		f.detach()
		done()
	}

	if x.drive(f) && f.onDone != nil {
		end := f.onDone
		f.onDone = nil
		end()
	}
}

// detach removes f from its parent's frames once it has ended, and its
// variables with it.
func (f *frame) detach() {
	f.vars.release()

	if p := f.parent; p != nil {
		if i := slices.Index(p.children, f); i >= 0 {
			p.children = slices.Delete(p.children, i, i+1)
		}
	}
}

// varStore is LocalStack's VariableStore: the variables a frame assigns, and
// read only, those of the scopes it is nested in.
type varStore struct {
	outer map[string]any
	inner *Object
	// trace are the variables the state assigned, as JSON text.
	trace map[string]string
	// parent is the store outer was copied from. It does not change while v
	// is in use: the frame it belongs to waits for v's.
	parent *varStore
	// queried are the variables of inner as the JSONata engine holds them,
	// once an expression has read them.
	queried map[string]any
	// sizes are the bytes each variable of inner counts in stored, the bytes
	// of all variables of the execution, which its stores share.
	sizes  map[string]int
	stored *int
	// saved are the variables a redrive gets, nil before the frame has any.
	saved *savedVars
}

func newVarStore(parent *varStore) *varStore {
	v := &varStore{outer: map[string]any{}, inner: NewObject(), parent: parent, stored: new(int)}

	if parent != nil {
		v.stored = parent.stored

		maps.Copy(v.outer, parent.outer)

		for _, k := range parent.inner.Keys() {
			v.outer[k] = parent.inner.Value(k)
		}
	}

	return v
}

func (v *varStore) get(name string) (any, bool) {
	if x, ok := v.inner.Get(name); ok {
		return x, true
	}

	x, ok := v.outer[name]

	return x, ok
}

// query is get for the JSONata engine, in the form its values have.
func (v *varStore) query(name string) (any, bool) {
	x, ok := v.inner.Get(name)
	if !ok {
		if v.parent == nil {
			return nil, false
		}

		return v.parent.query(name)
	}

	q, ok := v.queried[name]
	if !ok {
		if v.queried == nil {
			v.queried = map[string]any{}
		}

		q = toQuery(x)
		v.queried[name] = q
	}

	return q, true
}

// outerWriteError is an assignment to a variable of an enclosing scope.
type outerWriteError struct {
	name  string
	value any
}

func (e *outerWriteError) Error() string {
	return "IllegalOuterScopeWrite Cannot bind value '" + pyStr(e.value) + "' to variable '" + e.name +
		"' as it belongs to an outer scope."
}

// The most bytes one variable and the variables of one Assign come to, and all
// variables of an execution together, as AWS documents them.
const (
	maxAssignBytes = 256 * 1024
	maxStoredBytes = 10 * 1024 * 1024
)

// sizeLimitError is a value over one of AWS's limits: what is over it.
type sizeLimitError struct {
	what  string
	limit int64
}

func (e *sizeLimitError) Error() string {
	return "The size of " + e.what + " is over the maximum of " + itoa(e.limit) + " bytes."
}

// set assigns bindings, or none of them when they pass a limit. A variable is
// measured as the output of a state is.
func (v *varStore) set(bindings []binding) error {
	texts, sizes := make([]string, len(bindings)), make([]int, len(bindings))
	total, stored := 0, *v.stored

	for i, b := range bindings {
		texts[i] = Compact(b.value)
		sizes[i] = spacedLen(texts[i])
		total += sizes[i]
		stored += sizes[i] - v.sizes[b.name]

		switch {
		case sizes[i] > maxAssignBytes:
			return &sizeLimitError{what: "the variable '" + b.name + "'", limit: maxAssignBytes}
		case total > maxAssignBytes:
			return &sizeLimitError{what: "the variables of one Assign", limit: maxAssignBytes}
		}
	}

	if stored > maxStoredBytes {
		return &sizeLimitError{what: "all variables of the execution", limit: maxStoredBytes}
	}

	for i, b := range bindings {
		if _, ok := v.outer[b.name]; ok {
			return &outerWriteError{name: b.name, value: b.value}
		}

		v.store(b, texts[i], sizes[i])
	}

	return nil
}

// store sets the variable b, whose JSON text and size are given.
func (v *varStore) store(b binding, text string, size int) {
	if v.trace == nil {
		v.trace = map[string]string{}
	}

	if v.sizes == nil {
		v.sizes = map[string]int{}
	}

	*v.stored += size - v.sizes[b.name]
	v.sizes[b.name] = size
	v.trace[b.name] = text

	v.inner.Set(b.name, b.value)
	delete(v.queried, b.name)
}

// release takes the variables of v out of the bytes the execution stores: the
// frame they belong to has ended. A frame can end and be cancelled after, so
// the second time does nothing.
func (v *varStore) release() {
	for _, size := range v.sizes {
		*v.stored -= size
	}

	v.sizes = nil
}

// assigned is the variables the state assigned, as its exited event shows
// them, and resets the trace.
func (v *varStore) assigned() map[string]string {
	out := v.trace
	v.trace = nil

	return out
}

// setVariables sets the variables that the state f is at assigns. AWS
// documents the limits on them and not the error of an Assign that passes one:
// it is the error of an output over 256 KiB.
func (f *frame) setVariables(bindings []binding) error {
	err := f.vars.set(bindings)
	if over, ok := errors.AsType[*sizeLimitError](err); ok {
		return f.newFailure(&f.hist, evTaskFailed, statesDataLimit, over.Error())
	}

	return err
}

// pyException is the Python exception an error stands for: its type name and
// its str().
func pyException(err error) (string, string) {
	var (
		pe  *pyError
		nv  *noVariableError
		ow  *outerWriteError
		np  *noPathError
		fld *fieldError
	)

	switch {
	case errors.As(err, &fld):
		return pyException(fld.err)
	case errors.As(err, &pe):
		return pe.kind, pe.msg
	case errors.As(err, &nv):
		return "NoSuchVariable", nv.Error()
	case errors.As(err, &ow):
		return "IllegalOuterScopeWrite", ow.Error()
	case errors.As(err, &np):
		return "NoSuchJsonPathError", np.Error()
	default:
		return "RuntimeError", err.Error()
	}
}
