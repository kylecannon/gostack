package asl

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
)

// Task states: an optimized service integration, a Lambda function named by
// its ARN, or an activity. An attempt that waits, on its call, a task token
// or an activity poller, parks the frame as a Wait state does: its entries in
// the execution's timers are what a stop or a timeout wakes, and the answer
// re-enters the execution through turn.

const (
	// defaultTaskTimeout is LocalStack's TimeoutSeconds.DEFAULT_TIMEOUT_SECONDS:
	// the timeout of a Task state that sets none, which its events leave out.
	defaultTaskTimeout = 99999999
	// heartbeatTimeout is the timeout of a Task state that sets a heartbeat and
	// no timeout, which its events leave out too.
	heartbeatTimeout = 60
	// waitForTaskToken is the integration pattern of a task that waits for
	// SendTaskSuccess or SendTaskFailure.
	waitForTaskToken = "waitForTaskToken"
	// syncPattern and sync2Pattern are the patterns of a task that waits for
	// the execution it started to end.
	syncPattern  = "sync"
	sync2Pattern = "sync:2"
	// syncPoll is how often such a task looks at its execution: LocalStack's
	// _DELAY_SECONDS_SYNC_CONDITION_CHECK.
	syncPoll = 500 * time.Millisecond
	// lambdaService and statesService are the services of the ARNs a Task
	// state's Resource names.
	lambdaService   = "lambda"
	statesService   = "states"
	dynamodbService = "dynamodb"
	// sdkResourceParts is the number of ':' parts of an aws-sdk resource:
	// arn:<partition>:states:::aws-sdk:<api>:<action>.
	sdkResourceParts = 8
	// arnRegion is the place of the region among an ARN's ':' parts.
	arnRegion = 3
)

type resourceKind int

const (
	resourceUnsupported resourceKind = iota
	resourceService
	resourceLambda
	resourceActivity
)

// taskResource is a Task state's Resource, as LocalStack's ResourceARN reads
// it.
type taskResource struct {
	arn  string
	kind resourceKind
	// region is the region the ARN names, "" for none.
	region string
	// service, action and condition are those of a service integration:
	// arn:<partition>:states:::<service>:<action>[.<condition>]. The service of
	// arn:<partition>:states:::aws-sdk:<api>:<action> is "aws-sdk:<api>".
	service, action, condition string
	// api is the service the integration calls: its service, or the <api> of
	// an aws-sdk one.
	api  string
	spec *serviceTask
}

// parseResource reads a Task state's Resource. A service integration this
// emulator does not implement, or one with a pattern it does not support, is
// resourceUnsupported.
func parseResource(arn string) taskResource {
	r := taskResource{arn: arn}

	parts := strings.Split(arn, ":")
	if len(parts) < 7 || parts[0] != arnWord {
		return r
	}

	r.region = parts[3]

	switch {
	case parts[2] == lambdaService && parts[5] == "function":
		r.kind = resourceLambda
	case parts[2] == statesService && parts[5] == "activity":
		r.kind = resourceActivity
	case parts[2] == statesService && parts[3] == "" && parts[4] == "":
		name, rest := parts[5], parts[6:]
		r.service, r.api = name, name

		if name == awsSDK {
			if len(parts) < sdkResourceParts {
				return r
			}

			r.api, rest = parts[6], parts[7:]
			r.service = awsSDK + ":" + r.api
		}

		r.action, r.condition, _ = strings.Cut(strings.Join(rest, ":"), ".")

		spec := serviceTasks[name]
		if spec == nil || spec.action(r.action) == nil {
			return r
		}

		if !spec.supports(r.condition) {
			return r
		}

		r.kind, r.spec = resourceService, spec
	default:
	}

	return r
}

// name is the resource a service task's events name: its action, with the
// pattern it waits by.
func (r taskResource) name() string {
	if r.condition != "" {
		return r.action + "." + r.condition
	}

	return r.action
}

// taskTimeouts are the timeout and heartbeat of one attempt, in seconds.
type taskTimeouts struct {
	timeout int64
	// shown is whether the events name the timeout: the state set one.
	shown     bool
	heartbeat int64
}

// taskTimeouts evaluates the timeout and heartbeat of st against the state's
// input, following the event h is at.
func (f *frame) taskTimeouts(h *histCtx, st *State, input any) (taskTimeouts, error) {
	if st.queries != nil {
		return f.query.timeouts(h, st)
	}

	to := taskTimeouts{timeout: defaultTaskTimeout}

	var err error

	switch {
	case st.TimeoutSecondsPath != "":
		to.timeout, err = f.secondsAt(h, st.TimeoutSecondsPath, "TimeoutSecondsPath", input)
		to.shown = true
	case st.TimeoutSeconds > 0:
		to.timeout = st.TimeoutSeconds
		to.shown = to.timeout != defaultTaskTimeout
	case st.HeartbeatSeconds > 0 || st.HeartbeatSecondsPath != "":
		to.timeout = heartbeatTimeout
	default:
	}

	if err != nil {
		return to, err
	}

	switch {
	case st.HeartbeatSecondsPath != "":
		to.heartbeat, err = f.secondsAt(h, st.HeartbeatSecondsPath, "HeartbeatSecondsPath", input)
	case st.HeartbeatSeconds > 0:
		to.heartbeat = st.HeartbeatSeconds
	default:
	}

	return to, err
}

// secondsAt is the number of seconds path finds in input.
func (f *frame) secondsAt(h *histCtx, path, field string, input any) (int64, error) {
	v, err := f.scope(input).sample(path)
	if np, ok := errors.AsType[*noPathError](err); ok {
		rest := ""
		if len(np.path) > len("$.") {
			rest = np.path[len("$."):]
		}

		return 0, f.newFailure(h, evExecutionFailed, statesRuntime,
			"Invalid path '"+np.path+"' : No results for path: $['"+rest+"']")
	}

	if err != nil {
		return 0, err
	}

	if n, ok := v.(int64); ok && n > 0 {
		return n, nil
	}

	if n, ok := toFloat(v); ok && n > 0 {
		return int64(n), nil
	}

	return 0, valueError("Expected non-negative integer for " + field + ", got '" + pyStr(v) + "' instead.")
}

// uncaughtError is a failure the Retry and Catch of its state never see:
// the FailureEventException an activity task raises again.
type uncaughtError struct {
	fl *Failure
}

func (u *uncaughtError) Error() string { return u.fl.Error() }

// taskRun is one attempt of a Task state.
type taskRun struct {
	x    *Execution
	f    *frame
	st   *State
	tf   *histCtx
	res  taskResource
	done func(any, error)
	over bool
	// holds are the attempt's entries in the execution's timers.
	holds []*timer
	// beat is the heartbeat timer, nil while none runs.
	beat *timer
}

// enterTask gives a Task state with a pattern its task token, in the context
// object and with the host, for as long as the state runs, and returns its
// continuation. As LocalStack's StateTaskServiceCallback does, any pattern of
// an integration that supports waitForTaskToken gets one.
func (x *Execution) enterTask(f *frame, st *State, k func(stateResult)) func(stateResult) {
	if st.task.kind != resourceService || st.task.condition == "" || !st.task.spec.callbacks {
		return k
	}

	token := x.ts.contextToken()
	if token == "" {
		token = NewUUID()
	}
	f.ctx.Set("Task", obj("Token", token))
	f.task = x.newCallback(token)
	// A TestState run keeps its token to itself: its execution is in no
	// registry, and a token it names may be another execution's.
	if x.ts == nil {
		f.task.unregister = x.host.Register(f.task)
	}

	return func(r stateResult) {
		f.ctx.Delete("Task")
		f.task = nil
		k(r)
	}
}

// task runs one attempt of a Task state in the frame history tf.
func (x *Execution) task(f *frame, st *State, tf *histCtx, input any, done func(any, error)) {
	t := &taskRun{x: x, f: f, st: st, tf: tf, res: st.task, done: done}

	if t.res.kind == resourceUnsupported && x.ts.hasMock() {
		// As LocalStack's StateTaskService, the Parameters come first.
		_, err := f.parameters(tf, st, input, NewObject())
		if err != nil {
			t.finish(nil, err)

			return
		}

		out, err := x.ts.answer()
		t.finish(out, err)

		return
	}

	if t.res.kind == resourceUnsupported {
		t.finish(nil, &Failure{
			Event: evTaskFailed, Name: new(statesRuntime), States: true,
			Cause: new("The resource '" + st.Resource + "' of state '" + st.Name + "' is not supported by this emulator."),
		})

		return
	}

	to, err := f.taskTimeouts(tf, st, input)
	if err != nil {
		fl, ok := errors.AsType[*Failure](err)
		if ok && t.res.kind == resourceActivity && !fl.recorded {
			err = &uncaughtError{fl: fl}
		}

		t.finish(nil, err)

		return
	}

	switch t.res.kind {
	case resourceService:
		x.serviceTask(t, input, to)
	case resourceLambda:
		x.lambdaTask(t, input, to)
	default:
		x.activityTask(t, input, to)
	}
}

// finish ends the attempt with its result, once.
func (t *taskRun) finish(out any, err error) {
	if t.over {
		return
	}

	t.over = true

	for _, h := range t.holds {
		t.x.unhold(h)
	}

	t.holds, t.beat = nil, nil

	fl, ok := errors.AsType[*Failure](err)
	if ok && fl.state == "" {
		fl.state, fl.source = t.st.Name, t.f.follows(t.tf)
	}

	t.done(out, err)
}

// begin parks the attempt until it finishes, with its timeout running, and
// reports whether it goes on: an execution that has halted ends it here.
func (t *taskRun) begin(to taskTimeouts) bool {
	if !t.f.running() {
		t.finish(nil, nil)

		return false
	}

	// The anchor: whatever else the attempt waits on, a halt wakes this.
	t.hold(nil)

	if to.timeout != defaultTaskTimeout {
		t.after(to.timeout, func() { t.finish(nil, t.timedOut()) })
	}

	return true
}

// hold adds an entry for the attempt to the execution's timers. A halt wakes
// it, which cancels it and ends the attempt; finish cancels it too.
func (t *taskRun) hold(cancel func()) *timer {
	h := &timer{owner: t.f, cancel: cancel, fn: func() { t.finish(nil, nil) }}
	t.x.timers[h] = struct{}{}
	t.holds = append(t.holds, h)

	return h
}

// drop cancels h and forgets it.
func (t *taskRun) drop(h *timer) {
	t.x.unhold(h)
	t.holds = slices.DeleteFunc(t.holds, func(o *timer) bool { return o == h })
}

// unhold removes h from the timers and cancels it, and reports whether it was
// still there.
func (x *Execution) unhold(h *timer) bool {
	if _, ok := x.timers[h]; !ok {
		return false
	}

	delete(x.timers, h)

	if h.cancel != nil {
		h.cancel()
	}

	return true
}

// after runs fn once seconds have passed, unless the attempt has finished.
func (t *taskRun) after(seconds int64, fn func()) *timer {
	return t.afterDuration(secondsDuration(seconds), fn)
}

// afterDuration runs fn once d has passed, unless the attempt has finished.
func (t *taskRun) afterDuration(d time.Duration, fn func()) *timer {
	h := t.hold(nil)
	x := t.x
	h.cancel = x.host.After(d, func() {
		x.turn(func() {
			if x.unhold(h) {
				fn()
			}
		})
	})

	return h
}

// call makes c on a goroutine of its own and hands the answer to then, unless
// the attempt has finished or its frame was cancelled first.
func (t *taskRun) call(c *ServiceCall, then func(any, error)) {
	ctx, cancel := context.WithCancel(context.Background())
	h := t.hold(cancel)
	x := t.x

	go func() {
		out, err := callHost(ctx, x.host, c)

		x.turn(func() {
			if x.unhold(h) {
				then(out, err)
			}
		})
	}()
}

// callHost is host.Call, with a panic turned into an error: it runs on a
// goroutine nothing else recovers.
func callHost(ctx context.Context, host Host, c *ServiceCall) (out any, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, fmt.Errorf("internal error: %v", r)
		}
	}()

	return host.Call(ctx, c) //nolint:wrapcheck // the error is the task's cause as it is.
}

// await waits for c's outcome, with a heartbeat of that many seconds when it
// is not 0, and hands it to then.
func (t *taskRun) await(c *Callback, heartbeat int64, then func(*callbackOutcome)) {
	settle := func() {
		if t.over {
			return
		}

		c.wake, c.beat = nil, nil

		if t.beat != nil {
			t.drop(t.beat)
			t.beat = nil
		}

		then(c.outcome)
	}

	if c.outcome != nil {
		settle()

		return
	}

	c.wake = settle

	if heartbeat > 0 {
		c.beating = true
		c.beat = func() { t.heartbeat(heartbeat) }
		t.heartbeat(heartbeat)
	}
}

// heartbeat restarts the heartbeat timer.
func (t *taskRun) heartbeat(seconds int64) {
	if t.over {
		return
	}

	if t.beat != nil {
		t.drop(t.beat)
	}

	t.beat = t.after(seconds, func() { t.finish(nil, t.timedOut()) })
}

// timedOut is the failure of an attempt that ran out of time.
func (t *taskRun) timedOut() *Failure {
	fl := &Failure{Name: new(statesTimeout), States: true}

	switch t.res.kind {
	case resourceService:
		fl.Event = evTaskTimedOut
		fl.Resource, fl.ResourceType = new(t.res.name()), new(t.res.service)
	case resourceLambda:
		fl.Event = evLambdaTimedOut
	default:
		fl.Event = evActivityTimedOut
	}

	return fl
}

// failure is the failure an error of the attempt's call fails it with.
func (t *taskRun) failure(err error) error {
	if fl, ok := errors.AsType[*Failure](err); ok {
		return fl
	}

	switch t.res.kind {
	case resourceService:
		if s := t.res.spec; s.failure != nil {
			fl := s.failure(t.res, err)
			if fl != nil {
				return fl
			}
		}

		return &Failure{Event: evTaskFailed, Name: new(statesRuntime), Cause: new(err.Error()), States: true}
	case resourceLambda:
		return lambdaFunctionFailure(err)
	default:
		return &Failure{Event: evActivityFailed, Name: new(statesRuntime), Cause: new(err.Error()), States: true}
	}
}

// role is the role ARN of the state's Credentials, nil when it has none. A
// failed expression is recorded in h.
func (f *frame) role(h *histCtx, st *State, input any) (*string, error) {
	if st.Credentials == nil {
		return nil, nil //nolint:nilnil // no Credentials, and that is not an error
	}

	var (
		v   any
		err error
	)

	if t := st.queries[fieldCredentials]; t != nil {
		v, err = f.query.payload(h, fieldCredentials, t)
	} else {
		v, err = f.scope(input).template(st.Credentials)
	}

	if err != nil {
		return nil, err
	}

	o, _ := v.(*Object)
	if o == nil {
		return new(""), nil
	}

	arn, _ := o.Get("RoleArn")

	return new(pyStr(arn)), nil
}

// parameters is the Parameters of st evaluated against input, or the
// Arguments of a JSONata state, orElse when it has none. A failed expression
// is recorded in h.
func (f *frame) parameters(h *histCtx, st *State, input, orElse any) (any, error) {
	if st.queries != nil {
		t := st.queries[fieldArguments]
		if t == nil {
			return orElse, nil
		}

		args, err := f.query.payload(h, fieldArguments, t)
		if err == nil {
			f.x.ts.set("afterArguments", args)
		}

		return args, err
	}

	if st.Parameters == nil {
		f.x.ts.set("afterParameters", input)

		return orElse, nil
	}

	v, err := f.scope(input).template(st.Parameters)
	if err == nil {
		f.x.ts.set("afterParameters", v)
	}

	return v, err
}

// serviceTask runs an attempt of an optimized service integration:
// LocalStack's StateTaskService.
// taskScheduled is the TaskScheduled event of a call of r in region, with its
// parameters, the role of its Credentials and its timeouts.
func taskScheduled(r taskResource, region string, raw any, role *string, to taskTimeouts,
) *sfnapi.TaskScheduledEventDetails {
	d := &sfnapi.TaskScheduledEventDetails{
		ResourceType: new(r.service), Resource: new(r.name()), Region: new(region), Parameters: new(Spaced(raw)),
	}
	if to.shown {
		d.TimeoutInSeconds = new(to.timeout)
	}

	if to.heartbeat > 0 {
		d.HeartbeatInSeconds = new(to.heartbeat)
	}

	if role != nil {
		d.TaskCredentials = &sfnapi.TaskCredentials{RoleArn: role}
	}

	return d
}

func (x *Execution) serviceTask(t *taskRun, input any, to taskTimeouts) {
	f, st, r := t.f, t.st, t.res

	params, err := f.parameters(t.tf, st, input, NewObject())
	if err != nil {
		t.finish(nil, err)

		return
	}

	role, err := f.role(t.tf, st, input)
	if err != nil {
		t.finish(nil, err)

		return
	}

	raw := r.spec.filter(r.action, params)
	region := cmp.Or(r.region, x.region)

	x.addEvent(t.tf, evTaskScheduled, func(ev *sfnapi.HistoryEvent) {
		ev.TaskScheduledEventDetails = taskScheduled(r, region, raw, role, to)
	}, false)
	x.addEvent(t.tf, evTaskStarted, func(ev *sfnapi.HistoryEvent) {
		ev.TaskStartedEventDetails = &sfnapi.TaskStartedEventDetails{ResourceType: new(r.service), Resource: new(r.name())}
	}, false)

	if !t.begin(to) {
		return
	}

	call := &ServiceCall{
		Service: r.service, Action: r.action, Region: region, Parameters: r.spec.normalize(r.action, raw),
		Role: deref(role),
	}

	resp, mocked, err := x.mocked(st)

	switch {
	case err != nil:
		t.finish(nil, t.failure(err))
	case mocked && resp.Throw:
		t.finish(nil, resp.failure())
	case mocked:
		x.serviceAnswered(t, call, resp.Return, nil, true, to)
	default:
		t.call(call, func(out any, err error) { x.serviceAnswered(t, call, out, err, false, to) })
	}
}

// deref is *p, "" for a nil p.
func deref(p *string) string {
	if p == nil {
		return ""
	}

	return *p
}

// serviceAnswered goes on with a service task once its call answered.
//
//nolint:revive // flag-parameter: a mocked answer is used as it is and never waits for its token.
func (x *Execution) serviceAnswered(t *taskRun, call *ServiceCall, out any, err error, mocked bool, to taskTimeouts) {
	r := t.res

	if result := r.spec.action(r.action).result; err == nil && !mocked && result != nil {
		out, err = result(out)
	}

	if err != nil {
		t.finish(nil, t.failure(err))

		return
	}

	if r.spec.generic {
		out = x.host.Normalize(call, out)
	} else {
		out = r.spec.response(r.action, out)
	}

	if r.condition != "" {
		x.addEvent(t.tf, "TaskSubmitted", func(ev *sfnapi.HistoryEvent) {
			ev.TaskSubmittedEventDetails = &sfnapi.TaskSubmittedEventDetails{
				ResourceType: new(r.service), Resource: new(r.name()), Output: new(Spaced(out)),
				OutputDetails: untruncated(),
			}
		}, false)

		if !mocked {
			x.awaitPattern(t, call, out, to)

			return
		}
	}

	x.serviceSucceeded(t, out)
}

// awaitPattern waits for the outcome of a task with a pattern: the outcome its
// token gets, or, for .sync and .sync:2, the end of the execution its call
// started, whichever comes first.
func (x *Execution) awaitPattern(t *taskRun, call *ServiceCall, out any, to taskTimeouts) {
	r := t.res

	if t.f.task != nil {
		t.await(t.f.task, to.heartbeat, func(o *callbackOutcome) { x.callbackAnswered(t, o) })
	}

	if r.condition != syncPattern && r.condition != sync2Pattern {
		if t.f.task == nil {
			x.serviceSucceeded(t, out)
		}

		return
	}

	o, _ := out.(*Object)

	arn := getOrNone(o, "ExecutionArn")
	describe := &ServiceCall{
		Service: r.service, Action: "describeExecution", Region: call.Region, Role: call.Role,
		Parameters: obj("executionArn", arn),
	}

	x.syncPoll(t, describe)
}

// syncPoll describes the execution a .sync or .sync:2 task started, again
// every syncPoll while it runs, and ends the task with its outcome:
// LocalStack's sync resolvers.
func (x *Execution) syncPoll(t *taskRun, describe *ServiceCall) {
	t.call(describe, func(out any, err error) {
		if err != nil {
			t.finish(nil, t.failure(err))

			return
		}

		if t.res.condition == sync2Pattern {
			jsonMembers(out, "input", "output")
		}

		out = x.host.Normalize(describe, out)
		o, _ := out.(*Object)
		status := getOrNone(o, "Status")
		dropRedrive(o)

		switch status {
		case StatusRunning:
			t.afterDuration(syncPoll, func() { x.syncPoll(t, describe) })
		case StatusSucceeded:
			x.serviceSucceeded(t, out)
		default:
			fl := taskFailure(t.res, statesTaskFailed, Spaced(out))
			fl.States = true
			t.finish(nil, fl)
		}
	})
}

// dropRedrive takes what tells of redrives out of the description o of an
// execution that never had one. AWS has it there now, but LocalStack's tests
// compare .sync tasks with recordings from before there were redrives.
func dropRedrive(o *Object) {
	if !Equal(getOrNone(o, "RedriveCount"), int64(0)) {
		return
	}

	for _, m := range []string{"RedriveCount", "RedriveStatus", "RedriveStatusReason"} {
		o.Delete(m)
	}
}

// jsonMembers replaces each of the members of out that is a string with the
// JSON it holds.
func jsonMembers(out any, members ...string) {
	o, ok := out.(*Object)
	if !ok {
		return
	}

	for _, m := range members {
		v, _ := o.Get(m)
		if text, ok := v.(string); ok {
			parsed, err := ParseJSON(text)
			if err == nil {
				o.Set(m, parsed)
			}
		}
	}
}

// getOrNone is o's member k, nil when o is nil or has none.
func getOrNone(o *Object, k string) any {
	if o == nil {
		return nil
	}

	v, _ := o.Get(k)

	return v
}

// callbackAnswered ends a service task that waited for its token with the
// outcome SendTaskSuccess or SendTaskFailure gave.
func (x *Execution) callbackAnswered(t *taskRun, o *callbackOutcome) {
	r := t.res

	if o.failed {
		t.finish(nil, &Failure{
			Event: evTaskFailed, Name: o.errName, Cause: o.cause, Resource: new(r.name()),
			ResourceType: new(r.service), nullable: true,
		})

		return
	}

	v, err := ParseJSON(o.output)
	if err != nil {
		t.finish(nil, &Failure{Event: evTaskFailed, Name: new(statesRuntime), Cause: new(err.Error()), States: true})

		return
	}

	x.serviceSucceeded(t, v)
}

// serviceSucceeded records TaskSucceeded and ends the attempt with out.
func (x *Execution) serviceSucceeded(t *taskRun, out any) {
	r := t.res

	if spacedLen(Compact(out)) >= maxStateBytes {
		t.finish(nil, &Failure{
			Event: evTaskFailed, Name: new(statesDataLimit), States: true,
			Cause: new("The state/task '" + r.service + "' returned a result with a size exceeding the maximum " +
				"number of bytes service limit."),
			Resource: new(r.name()), ResourceType: new(r.service),
		})

		return
	}

	x.addEvent(t.tf, "TaskSucceeded", func(ev *sfnapi.HistoryEvent) {
		ev.TaskSucceededEventDetails = &sfnapi.TaskSucceededEventDetails{
			ResourceType: new(r.service), Resource: new(r.name()), Output: new(Spaced(out)),
			OutputDetails: untruncated(),
		}
	}, false)
	t.finish(out, nil)
}

// lambdaTask runs an attempt of a Task state whose Resource is a Lambda
// function's ARN: LocalStack's StateTaskLambda.
func (x *Execution) lambdaTask(t *taskRun, input any, to taskTimeouts) {
	f, st, r := t.f, t.st, t.res

	payload, err := f.parameters(t.tf, st, input, input)
	if err != nil {
		t.finish(nil, err)

		return
	}

	role, err := f.role(t.tf, st, input)
	if err != nil {
		t.finish(nil, err)

		return
	}

	x.addEvent(t.tf, "LambdaFunctionScheduled", func(ev *sfnapi.HistoryEvent) {
		d := &sfnapi.LambdaFunctionScheduledEventDetails{
			Resource: new(r.arn), Input: new(Spaced(payload)), InputDetails: untruncated(),
		}
		if to.shown {
			d.TimeoutInSeconds = new(to.timeout)
		}

		if role != nil {
			d.TaskCredentials = &sfnapi.TaskCredentials{RoleArn: role}
		}

		ev.LambdaFunctionScheduledEventDetails = d
	}, false)
	x.addEvent(t.tf, "LambdaFunctionStarted", nil, false)

	if !t.begin(to) {
		return
	}

	resp, mocked, err := x.mocked(st)

	switch {
	case err != nil:
		t.finish(nil, t.failure(err))
	case mocked && resp.Throw:
		t.finish(nil, resp.failure())
	case mocked:
		x.lambdaAnswered(t, clone(resp.Return), nil)
	default:
		call := &ServiceCall{
			Service: lambdaService, Action: "invoke", Region: cmp.Or(r.region, x.region),
			Parameters: obj("FunctionName", r.arn, "InvocationType", "RequestResponse", "Payload", payloadOf(payload)),
		}
		t.call(call, func(out any, err error) { x.lambdaAnswered(t, out, err) })
	}
}

// lambdaAnswered ends a Lambda function's task with its invocation's answer.
func (x *Execution) lambdaAnswered(t *taskRun, out any, err error) {
	if err == nil {
		out, err = lambdaResponse(out)
	}

	if err != nil {
		t.finish(nil, t.failure(err))

		return
	}

	if spacedLen(Compact(out)) >= maxStateBytes {
		t.finish(nil, &Failure{
			Event: evLambdaFailed, Name: new(statesDataLimit), States: true,
			Cause: new("The state/task '" + t.res.arn + "' returned a result with a size exceeding the maximum " +
				"number of bytes service limit."),
		})

		return
	}

	var payload any

	o, ok := out.(*Object)
	if ok {
		payload, ok = o.Get("Payload")
	}

	if !ok {
		t.finish(nil, t.failure(errors.New("'Payload'")))

		return
	}

	x.addEvent(t.tf, "LambdaFunctionSucceeded", func(ev *sfnapi.HistoryEvent) {
		ev.LambdaFunctionSucceededEventDetails = &sfnapi.LambdaFunctionSucceededEventDetails{
			Output: new(Spaced(payload)), OutputDetails: untruncated(),
		}
	}, false)
	t.finish(payload, nil)
}

// activityTask runs an attempt of a Task state whose Resource is an
// activity's ARN: LocalStack's StateTaskActivity. It waits for a poller to
// take the task, then for the poller's outcome.
func (x *Execution) activityTask(t *taskRun, input any, to taskTimeouts) {
	f, st, r := t.f, t.st, t.res

	in, err := f.parameters(t.tf, st, input, input)
	if err != nil {
		t.finish(nil, err)

		return
	}

	text, ok := in.(string)
	if !ok {
		text = Spaced(in)
	}

	if !t.begin(to) {
		return
	}

	token := NewUUID()
	f.ctx.Set("Task", obj("Token", token))

	// The token answers before the task is handed out, so a poller that takes
	// it at once can answer with it.
	c := x.newCallback(token)
	unregister := x.host.Register(c)

	cancel, ok := x.host.Schedule(&ActivityTask{ARN: r.arn, Token: token, Input: text, cb: c})
	if !ok {
		unregister()
		t.finish(nil, &uncaughtError{
			fl: f.newFailure(t.tf, evExecutionFailed, statesRuntime, "The activity activity_arn does not exist."),
		})

		return
	}

	// A poller that has not taken the task by the time the attempt ends never
	// gets it.
	t.hold(cancel)

	x.addEvent(t.tf, "ActivityScheduled", func(ev *sfnapi.HistoryEvent) {
		d := &sfnapi.ActivityScheduledEventDetails{Resource: new(r.arn), Input: new(text), InputDetails: untruncated()}
		if to.timeout != defaultTaskTimeout {
			d.TimeoutInSeconds = new(to.timeout)
		}

		if to.heartbeat > 0 {
			d.HeartbeatInSeconds = new(to.heartbeat)
		}

		ev.ActivityScheduledEventDetails = d
	}, false)

	c.start = func(name *string) {
		if t.over {
			return
		}

		x.addEvent(t.tf, "ActivityStarted", func(ev *sfnapi.HistoryEvent) {
			ev.ActivityStartedEventDetails = &sfnapi.ActivityStartedEventDetails{WorkerName: name}
		}, false)
		t.await(c, to.heartbeat, func(o *callbackOutcome) { x.activityAnswered(t, o) })
	}
}

// activityAnswered ends an activity task with its poller's outcome.
func (x *Execution) activityAnswered(t *taskRun, o *callbackOutcome) {
	if o.failed {
		t.finish(nil, &Failure{Event: evActivityFailed, Name: o.errName, Cause: o.cause, nullable: true})

		return
	}

	v, err := ParseJSON(o.output)
	if err != nil {
		t.finish(nil, t.failure(err))

		return
	}

	x.addEvent(t.tf, "ActivitySucceeded", func(ev *sfnapi.HistoryEvent) {
		ev.ActivitySucceededEventDetails = &sfnapi.ActivitySucceededEventDetails{
			Output: new(o.output), OutputDetails: untruncated(),
		}
	}, false)
	t.finish(v, nil)
}

// Callback is a task token SendTaskSuccess, SendTaskFailure and
// SendTaskHeartbeat answer: LocalStack's CallbackEndpoint. It answers for as
// long as the host keeps it registered, after its task has ended too, as
// LocalStack's callback pool keeps every endpoint of an execution. An outcome
// that arrives before the task waits is kept for it.
type Callback struct {
	// Token is the task token.
	Token string

	x *Execution
	// unregister removes the token from the host; the host calls nothing
	// else of it.
	unregister func()
	outcome    *callbackOutcome
	// beating is set once the task waits with a heartbeat: a heartbeat before
	// then is refused, as LocalStack refuses one with no heartbeat endpoint.
	beating bool
	// wake hands the outcome to the task waiting for it, beat restarts its
	// heartbeat and start tells an activity task a poller took it. Each is nil
	// while nothing waits for it.
	wake  func()
	beat  func()
	start func(name *string)
}

// callbackOutcome is what SendTaskSuccess or SendTaskFailure sent.
type callbackOutcome struct {
	output         string
	failed         bool
	errName, cause *string
}

func (x *Execution) newCallback(token string) *Callback {
	return &Callback{Token: token, x: x}
}

// Succeed is SendTaskSuccess with output, and reports whether the token's
// execution still runs.
func (c *Callback) Succeed(output string) bool {
	return c.notify(&callbackOutcome{output: output}, true)
}

// Fail is SendTaskFailure with the error and cause given. LocalStack looks
// for the token in every execution, ended or not, so it always takes it.
func (c *Callback) Fail(errName, cause *string) bool {
	return c.notify(&callbackOutcome{failed: true, errName: errName, cause: cause}, false)
}

// Heartbeat is SendTaskHeartbeat, and reports whether the token's execution
// still runs and its task has waited with a heartbeat.
func (c *Callback) Heartbeat() bool {
	ok := false

	c.x.turn(func() {
		if c.x.finished || !c.beating {
			return
		}

		ok = true

		if beat := c.beat; beat != nil {
			beat()
		}
	})

	return ok
}

//nolint:revive // flag-parameter: SendTaskSuccess looks only at running executions, SendTaskFailure at all.
func (c *Callback) notify(o *callbackOutcome, running bool) bool {
	ok := false

	c.x.turn(func() {
		if running && c.x.finished {
			return
		}

		ok = true
		c.outcome = o

		if wake := c.wake; wake != nil {
			wake()
		}
	})

	return ok
}

// ActivityTask is a task an activity task state handed its activity's
// pollers.
type ActivityTask struct {
	ARN   string
	Token string
	Input string
	cb    *Callback
}

// Start tells the execution that the poller called name, nil for none, took
// t.
func (t *ActivityTask) Start(name *string) {
	c := t.cb

	c.x.turn(func() {
		if start := c.start; start != nil {
			c.start = nil
			start(name)
		}
	})
}

// MockResponse is the answer of a mocked Task state to Calls calls in a row
// (one when 0): Return, or the error and cause of Throw.
type MockResponse struct {
	Return any
	Throw  bool
	Error  string
	Cause  string
	Calls  int
}

// failure is the failure a Throw response fails its task with.
func (m *MockResponse) failure() *Failure {
	return &Failure{Event: evTaskFailed, Name: new(m.Error), Cause: new(m.Cause)}
}

// MockCase is an SFN_MOCK_CONFIG test case: the answers of each state it
// mocks, in the order its calls get them. It is never changed, so executions
// share it.
type MockCase struct {
	responses map[string][]MockResponse
}

// NewMockCase is the test case that answers the calls of each state with its
// responses, in order.
func NewMockCase(responses map[string][]MockResponse) *MockCase {
	return &MockCase{responses: responses}
}

// mocked is the response the execution's test case gives st's next call, and
// whether the test case mocks st at all. Its Return is the execution's own
// copy.
func (x *Execution) mocked(st *State) (*MockResponse, bool, error) {
	m := x.cfg.Mock
	if m == nil {
		return nil, false, nil
	}

	list, ok := m.responses[st.Name]
	if !ok {
		return nil, false, nil
	}

	n := x.mockCalls[st.Name]
	x.mockCalls[st.Name] = n + 1

	left := n
	for i := range list {
		calls := max(list[i].Calls, 1)
		if left < calls {
			r := list[i]
			r.Return = clone(r.Return)

			return &r, true, nil
		}

		left -= calls
	}

	return nil, true, fmt.Errorf( //nolint:staticcheck // LocalStack's message as it is.
		"No Local mocked response definition for state '%s' and invocation number '%d'", st.Name, n)
}
