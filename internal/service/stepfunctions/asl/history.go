package asl

import (
	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/protocol"
)

// histCtx is LocalStack's EventHistoryContext: the id of the event the next
// event follows (source) and the id of the last event this context recorded.
// A frame starts from its parent's source, and the parent takes the larger of
// each id back when the frame closes.
type histCtx struct {
	source int64
	last   int64
	// mute drops the events recorded in the context: those of a distributed
	// Map state's items, which the execution's history leaves out. forget is
	// set in an item that is an EXPRESS execution, which a redrive starts again:
	// nothing is kept of it.
	mute, forget bool
	// budget counts the muted events of one distributed Map item, which has
	// a history limit of its own. It is nil outside such an item.
	budget *eventBudget
}

// eventBudget is the count of the events a distributed Map item recorded.
type eventBudget struct {
	used int32
}

// child is the context of a frame opened from h.
func (h *histCtx) child() histCtx {
	return histCtx{source: h.source, last: h.source, mute: h.mute, forget: h.forget, budget: h.budget}
}

// integrate takes back what a frame opened from h recorded.
func (h *histCtx) integrate(o histCtx) {
	h.source = max(h.source, o.source)
	h.last = max(h.last, o.last)
}

// addEvent records an event of type typ, which follows h's source, with the
// details set fills in. It becomes h's source unless keepSource is set.
//
//nolint:revive // flag-parameter: whether later events chain from this one, as LocalStack's history says.
func (x *Execution) addEvent(h *histCtx, typ string, set func(*sfnapi.HistoryEvent), keepSource bool) {
	switch {
	case x.finished:
		return
	case h.mute:
		if h.budget != nil {
			h.budget.used++
		}

		return
	case len(x.events) >= historyLimit-1 && !x.closing:
		// The last event the limit leaves room for is the one end records.
		if x.halt == haltNone {
			x.halt = haltHistoryFull
			x.wakeAll()
		}

		return
	}

	id := int64(len(x.events) + 1)
	prev := h.source

	ev := &sfnapi.HistoryEvent{
		Id:              &id,
		PreviousEventId: &prev,
		Type:            new(typ),
		Timestamp:       &protocol.Time{Time: x.host.Now()},
	}

	if set != nil {
		set(ev)
	}

	x.events = append(x.events, ev)

	h.last = id
	if !keepSource {
		h.source = id
	}
}

// untruncated is the data details every event carries: nothing is cut.
func untruncated() *sfnapi.HistoryEventExecutionDataDetails {
	return &sfnapi.HistoryEventExecutionDataDetails{Truncated: new(false)}
}

// stateEvents are the entered and exited event types of a state type. A Fail
// state has no exited event.
func stateEvents(typ string) (string, string) {
	switch typ {
	case typeFail:
		return "FailStateEntered", ""
	default:
		return typ + "StateEntered", typ + "StateExited"
	}
}

func enteredDetails(name string, input any) func(*sfnapi.HistoryEvent) {
	return func(ev *sfnapi.HistoryEvent) {
		ev.StateEnteredEventDetails = &sfnapi.StateEnteredEventDetails{
			Name: new(name), Input: new(Compact(input)), InputDetails: untruncated(),
		}
	}
}

// exitedDetails are the details of a state's exited event, its output given
// as Compact writes it.
func exitedDetails(name, output string, assigned map[string]string) func(*sfnapi.HistoryEvent) {
	return func(ev *sfnapi.HistoryEvent) {
		d := &sfnapi.StateExitedEventDetails{Name: new(name), Output: new(output), OutputDetails: untruncated()}
		if len(assigned) > 0 {
			d.AssignedVariables = assigned
			d.AssignedVariablesDetails = &sfnapi.AssignedVariablesDetails{Truncated: new(false)}
		}

		ev.StateExitedEventDetails = d
	}
}

func mapIterationDetails(typ, name string, index int) func(*sfnapi.HistoryEvent) {
	return func(ev *sfnapi.HistoryEvent) {
		//nolint:gosec // G115: an item index of an input under 256 KiB.
		d := &sfnapi.MapIterationEventDetails{Name: new(name), Index: new(int32(index))}

		switch typ {
		case "MapIterationStarted":
			ev.MapIterationStartedEventDetails = d
		case "MapIterationSucceeded":
			ev.MapIterationSucceededEventDetails = d
		case evMapIterationFailed:
			ev.MapIterationFailedEventDetails = d
		case evMapIterationAborted:
			ev.MapIterationAbortedEventDetails = d
		default:
		}
	}
}

// DetailsOf returns the details of an event, the member of HistoryEvent its
// type fills in, or nil when it has none. The logging of an execution writes
// them as a record's details.
func DetailsOf(ev *sfnapi.HistoryEvent) any {
	for _, d := range []any{
		ev.ExecutionStartedEventDetails, ev.ExecutionSucceededEventDetails, ev.ExecutionFailedEventDetails,
		ev.ExecutionAbortedEventDetails, ev.ExecutionTimedOutEventDetails, ev.StateEnteredEventDetails,
		ev.StateExitedEventDetails, ev.TaskFailedEventDetails, ev.EvaluationFailedEventDetails,
		ev.MapStateStartedEventDetails, ev.MapIterationStartedEventDetails, ev.MapIterationSucceededEventDetails,
		ev.MapIterationFailedEventDetails, ev.MapIterationAbortedEventDetails, ev.MapRunStartedEventDetails,
		ev.MapRunFailedEventDetails, ev.TaskScheduledEventDetails, ev.TaskStartedEventDetails,
		ev.TaskSubmittedEventDetails, ev.TaskSucceededEventDetails, ev.TaskTimedOutEventDetails,
		ev.LambdaFunctionScheduledEventDetails, ev.LambdaFunctionSucceededEventDetails,
		ev.LambdaFunctionFailedEventDetails, ev.LambdaFunctionTimedOutEventDetails, ev.ActivityScheduledEventDetails,
		ev.ActivityStartedEventDetails, ev.ActivitySucceededEventDetails, ev.ActivityFailedEventDetails,
		ev.ActivityTimedOutEventDetails, ev.ExecutionRedrivenEventDetails, ev.MapRunRedrivenEventDetails,
	} {
		if !isNilPointer(d) {
			return d
		}
	}

	return nil
}

func isNilPointer(d any) bool {
	switch t := d.(type) {
	case *sfnapi.ExecutionStartedEventDetails:
		return t == nil
	case *sfnapi.ExecutionSucceededEventDetails:
		return t == nil
	case *sfnapi.ExecutionFailedEventDetails:
		return t == nil
	case *sfnapi.ExecutionAbortedEventDetails:
		return t == nil
	case *sfnapi.ExecutionTimedOutEventDetails:
		return t == nil
	case *sfnapi.ExecutionRedrivenEventDetails:
		return t == nil
	case *sfnapi.StateEnteredEventDetails:
		return t == nil
	case *sfnapi.StateExitedEventDetails:
		return t == nil
	case *sfnapi.TaskFailedEventDetails:
		return t == nil
	case *sfnapi.EvaluationFailedEventDetails:
		return t == nil
	case *sfnapi.MapStateStartedEventDetails:
		return t == nil
	case *sfnapi.MapIterationEventDetails:
		return t == nil
	case *sfnapi.MapRunStartedEventDetails:
		return t == nil
	case *sfnapi.MapRunFailedEventDetails:
		return t == nil
	case *sfnapi.MapRunRedrivenEventDetails:
		return t == nil
	default:
		return isNilTaskPointer(d)
	}
}

// isNilTaskPointer is isNilPointer for the details of a Task state's events.
func isNilTaskPointer(d any) bool {
	switch t := d.(type) {
	case *sfnapi.TaskScheduledEventDetails:
		return t == nil
	case *sfnapi.TaskStartedEventDetails:
		return t == nil
	case *sfnapi.TaskSubmittedEventDetails:
		return t == nil
	case *sfnapi.TaskSucceededEventDetails:
		return t == nil
	case *sfnapi.TaskTimedOutEventDetails:
		return t == nil
	case *sfnapi.LambdaFunctionScheduledEventDetails:
		return t == nil
	case *sfnapi.LambdaFunctionSucceededEventDetails:
		return t == nil
	case *sfnapi.LambdaFunctionFailedEventDetails:
		return t == nil
	case *sfnapi.LambdaFunctionTimedOutEventDetails:
		return t == nil
	case *sfnapi.ActivityScheduledEventDetails:
		return t == nil
	case *sfnapi.ActivityStartedEventDetails:
		return t == nil
	case *sfnapi.ActivitySucceededEventDetails:
		return t == nil
	case *sfnapi.ActivityFailedEventDetails:
		return t == nil
	case *sfnapi.ActivityTimedOutEventDetails:
		return t == nil
	}

	return true
}

// History event types named more than once.
const (
	evExecutionFailed     = "ExecutionFailed"
	evEvaluationFailed    = "EvaluationFailed"
	evTaskFailed          = "TaskFailed"
	evTaskScheduled       = "TaskScheduled"
	evTaskStarted         = "TaskStarted"
	evMapIterationFailed  = "MapIterationFailed"
	evMapIterationAborted = "MapIterationAborted"
	evTaskTimedOut        = "TaskTimedOut"
	evLambdaFailed        = "LambdaFunctionFailed"
	evLambdaTimedOut      = "LambdaFunctionTimedOut"
	evActivityFailed      = "ActivityFailed"
	evActivityTimedOut    = "ActivityTimedOut"
)

// Failure is an error a state raised: LocalStack's FailureEvent. Event is the
// history event type it records when a state records it, and the kind of its
// details.
type Failure struct { //nolint:errname // LocalStack's FailureEvent, by the name its docs use.
	Event string
	Name  *string
	Cause *string
	// States marks an error name of the States.* family, which
	// States.TaskFailed does not match.
	States   bool
	Location *string
	Resource *string
	// ResourceType goes with Resource in a TaskFailed event.
	ResourceType *string
	// state and source are the state the failure arose in and the event it
	// followed, which a States.Runtime cause names.
	state  string
	source int64
	// runtime marks a Python exception that the program loop ends the
	// execution with: error States.Runtime and Cause as written.
	runtime bool
	// nullable marks a failure whose event names its error and cause even
	// when they are null, as a SendTaskFailure without them does: a Catch
	// hands them on as null rather than "".
	nullable bool
	// recorded marks a failure whose event is in the history already, and
	// verbatim that of an expression in a JSONata state, whose Cause names its
	// state and event already.
	recorded bool
	verbatim bool
}

// Error names of the States family.
const (
	statesRuntime        = "States.Runtime"
	statesTaskFailed     = "States.TaskFailed"
	statesAll            = "States.ALL"
	statesQueryEvalError = "States.QueryEvaluationError"
	statesDataLimit      = "States.DataLimitExceeded"
	statesTimeout        = "States.Timeout"
)

// Error is the failure as text, so that it travels as an error.
func (fl *Failure) Error() string {
	if fl.Cause == nil {
		return fl.errorName()
	}

	return fl.errorName() + ": " + *fl.Cause
}

func (fl *Failure) errorName() string {
	if fl.Name == nil {
		return ""
	}

	return *fl.Name
}

// matches reports whether a Retry or Catch ErrorEquals list matches fl.
func (fl *Failure) matches(names []string) bool {
	for _, n := range names {
		switch {
		case n == statesAll:
			return true
		case n == statesTaskFailed && !fl.States:
			return true
		case fl.Name != nil && n == *fl.Name:
			return true
		}
	}

	return false
}

// setEvent fills in the details of fl's event.
func (fl *Failure) setEvent(ev *sfnapi.HistoryEvent) {
	switch fl.Event {
	case evTaskFailed:
		ev.TaskFailedEventDetails = &sfnapi.TaskFailedEventDetails{
			Error: fl.Name, Cause: fl.Cause, Resource: fl.Resource, ResourceType: fl.ResourceType,
		}
	case evEvaluationFailed:
		ev.EvaluationFailedEventDetails = &sfnapi.EvaluationFailedEventDetails{
			Error: fl.Name, Cause: fl.decorated(), Location: fl.Location, State: new(fl.state),
		}
	case evTaskTimedOut:
		ev.TaskTimedOutEventDetails = &sfnapi.TaskTimedOutEventDetails{
			Error: fl.Name, Cause: fl.Cause, Resource: fl.Resource, ResourceType: fl.ResourceType,
		}
	case evLambdaFailed:
		ev.LambdaFunctionFailedEventDetails = &sfnapi.LambdaFunctionFailedEventDetails{Error: fl.Name, Cause: fl.Cause}
	case evLambdaTimedOut:
		ev.LambdaFunctionTimedOutEventDetails = &sfnapi.LambdaFunctionTimedOutEventDetails{
			Error: fl.Name, Cause: fl.Cause,
		}
	case evActivityFailed:
		ev.ActivityFailedEventDetails = &sfnapi.ActivityFailedEventDetails{Error: fl.Name, Cause: fl.Cause}
	case evActivityTimedOut:
		ev.ActivityTimedOutEventDetails = &sfnapi.ActivityTimedOutEventDetails{Error: fl.Name, Cause: fl.Cause}
	default:
		ev.ExecutionFailedEventDetails = &sfnapi.ExecutionFailedEventDetails{Error: fl.Name, Cause: fl.Cause}
	}
}

// errorOutput is the value a Catch hands on: the error and the cause, "" for
// either the failure does not name, or null when it is nullable.
func (fl *Failure) errorOutput() *Object {
	var e, c any = "", ""
	if fl.nullable {
		e, c = nil, nil
	}

	if fl.Name != nil {
		e = *fl.Name
	}

	if fl.Cause != nil {
		c = *fl.Cause
	}

	return obj("Error", e, "Cause", c)
}

// decorated is the cause the execution fails with: a States.Runtime or
// States.QueryEvaluationError cause names the state and the event it was
// entered at.
func (fl *Failure) decorated() *string {
	if fl.Cause == nil || *fl.Cause == "" {
		return nil
	}

	if e := fl.errorName(); !fl.verbatim && (e == statesRuntime || e == statesQueryEvalError) {
		return new("An error occurred while executing the state '" + fl.state + "' (entered at the event id #" +
			itoa(fl.source) + "). " + *fl.Cause)
	}

	return fl.Cause
}

// executionDetails are the error and cause an uncaught failure ends a program
// with.
func (fl *Failure) executionDetails() (*string, *string) {
	if fl.runtime {
		return new(statesRuntime), fl.Cause
	}

	var e *string
	if fl.Name != nil && *fl.Name != "" {
		e = fl.Name
	}

	return e, fl.decorated()
}
