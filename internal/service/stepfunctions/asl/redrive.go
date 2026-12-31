package asl

import (
	"errors"
	"maps"
	"strings"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/pyjson"
)

// A redrive goes on with an execution that failed, timed out or was stopped.
// The run that ended stays ended. Redrive makes a new one, which takes over its
// history and what it kept: a record of each frame that had not finished. A
// record names events rather than holding values, since the history has every
// input, output and variable as text. The child executions of a distributed Map
// have no events, so theirs holds the texts itself (map-run-redrive.go).
//
// What a record is made of is kept up while the execution runs, because a
// frame that ends is detached from its parent, and a Parallel or Map state that
// fails cancels the others: frame.at and savedVars change where a state is
// entered and exited, and frame.progress is set where an attempt starts.

// RedriveHistoryLimit is how many events the history of an execution holds that
// has no room for a redrive: ExecutionRedriven and one event more.
const RedriveHistoryLimit = historyLimit - 1

// errNothingLeft is the error of a redrive of an execution that runs, succeeded,
// was redriven already or has no room in its history.
var errNothingLeft = errors.New("the execution kept nothing to go on from")

// redriveState is what a run knows of the redrives of its execution.
type redriveState struct {
	// count is how many there were up to this run, and date when the last was.
	// Neither changes.
	count int
	date  time.Time
	// event is the ExecutionRedriven event the run began with, 0 before that
	// and in the first run of an execution.
	event int64
	// left is what a run that ended short of its program keeps of its root
	// frame for Redrive, and what the run Redrive makes of it starts from.
	left *record
}

// record is what an execution that ended short of its program keeps of a frame
// whose program had not finished.
type record struct {
	// state is the state the frame was at, and place where it was as to it.
	state string
	place place
	// events is how many events a child execution of a distributed Map had
	// recorded, 0 in the record of any other frame. They count on.
	events int32
	// at is the event that holds the input of state as text: its entered
	// event, or the exited event of the state before when it was not entered
	// yet. It is 0 for a program that had not begun, and in a child execution.
	at int64
	// input is the input of state as saved makes it when no event holds it, or
	// its text does not read back as it, and nil otherwise.
	input any
	// entered is the EnteredTime of a state that no event shows.
	entered string
	vars    *savedVars
	// progress is how far state had come, nil when it is no Parallel or Map
	// state or has to run whole.
	progress *progress
}

// savedText is a value an ended execution keeps as text.
type savedText string

// saved is what an ended execution keeps of v where no event shows it: the text
// of it, or v itself when that does not read back as it.
func saved(v any) any {
	if _, ok := v.(savedText); ok || !pyjson.ReadsBack(v) {
		return v
	}

	// The text as it is written has room left behind it.
	return savedText(strings.Clone(Compact(v)))
}

// restored is the value that saved made v of.
func restored(v any) (any, error) {
	if text, ok := v.(savedText); ok {
		return ParseJSON(string(text))
	}

	return clone(v), nil
}

// savedVars are the variables of a frame as its exited events left them. What
// a state assigned that failed after it is not among them: the state runs
// again, and reads what it read the first time.
type savedVars struct {
	// texts are the variables as text, the strings of the exited events where
	// there are any.
	texts map[string]string
	// shared is set while texts is the map of the one event that assigned
	// variables, which must not change.
	shared bool
	// values are the variables whose text does not read back as their value.
	values map[string]any
}

// place is where a frame is as to the state its next names.
type place uint8

const (
	// placeStart is before the first state: the program has not begun.
	placeStart place = iota
	// placeEntered is in the state, and placeLeft between it and the one before,
	// which the frame has left.
	placeEntered
	placeLeft
)

// progress is how far one attempt of a Parallel or a Map state has come. Its
// methods do nothing on a nil progress, which is that of an execution that
// cannot be redriven.
type progress struct {
	// size is how many branches or items the attempt has, 0 when an ItemReader
	// reads the items.
	size int
	// parts are its branches, or its items up to the last one opened, and none
	// in a distributed Map state, which has children instead.
	parts    []part
	children *childProgress
	// resumed is set until the attempt that goes on from it starts.
	resumed bool
}

// partState is what has become of a part, or of a child execution of a
// distributed Map.
type partState uint8

const (
	// partWaiting has not started.
	partWaiting partState = iota
	// partOpen runs, or did when its run ended short of its program.
	partOpen
	partSucceeded
	// partFailed, partAborted and partLost are child executions alone: a branch
	// or an item that fails ends its state. A lost one failed and cannot be
	// redriven.
	partFailed
	partAborted
	partLost
)

// settled reports whether a redrive leaves a part in state s as it is.
func (s partState) settled() bool { return s == partSucceeded || s == partLost }

// redrivable reports whether a child in state s has ended and runs again after a
// redrive.
func (s partState) redrivable() bool { return s == partFailed || s == partAborted }

// part is a branch of a Parallel state or an item of an inline Map state.
type part struct {
	state partState
	// output is the exited event that holds the output of a part that has
	// succeeded, 0 when value is the output: no event shows it, or its text does
	// not read back as it. Once the execution has ended value is as saved makes
	// it.
	output int32
	// frame runs a part that is open.
	frame *frame
	// left is what the run before a redrive left of an open part, nil once a
	// frame goes on with it.
	left  *record
	value any
}

// kept reports whether f keeps what a redrive needs.
func (f *frame) kept() bool { return f.x.cfg.Redrivable && !f.hist.forget }

// newProgress is the progress of an attempt of size branches or items that
// starts now, the first of which are parts already.
func (f *frame) newProgress(size, parts int) *progress {
	if !f.kept() {
		return nil
	}

	return &progress{size: size, parts: make([]part, parts, size)}
}

// goesOn reports whether the attempt of size branches or items that starts now
// goes on with that of the run before. Only the first attempt after a redrive
// does, and not when the Items of a Map state came to another number of them.
func (f *frame) goesOn(size int) bool {
	p := f.progress
	if p == nil || !p.resumed || p.size != size {
		return false
	}

	p.resumed = false

	return true
}

// open notes that c runs the part i, and returns what the run before a redrive
// left of it, nil for a part that starts afresh. Parts open in order.
func (p *progress) open(i int, c *frame) *record {
	if p == nil {
		return nil
	}

	if i == len(p.parts) {
		p.parts = append(p.parts, part{state: partWaiting})
	}

	q := &p.parts[i]
	left := q.left
	q.state, q.frame, q.left = partOpen, c, nil

	return left
}

// ended notes the end of c, which ran the part i. A frame that a stop or a
// timeout cut short has not reached the end of its program.
func (p *progress) ended(i int, c *frame) {
	if p == nil || c.status != frameEnded {
		return
	}

	p.parts[i] = part{state: partSucceeded, value: c.input}
	if c.at != 0 && c.x.events[c.at-1].StateExitedEventDetails != nil && pyjson.ReadsBack(c.input) {
		//nolint:gosec // G115: a history has at most 25,000 events.
		p.parts[i].output, p.parts[i].value = int32(c.at), nil
	}
}

// settled reports whether the part or the child i is not to run.
func (p *progress) settled(i int) bool {
	switch {
	case p == nil:
		return false
	case p.children != nil:
		return i < len(p.children.states) && p.children.states[i].settled()
	default:
		return i < len(p.parts) && p.parts[i].state.settled()
	}
}

// save makes p what an ended execution keeps: no frame, and no value where its
// text does. It does nothing the second time.
func (p *progress) save() {
	if p == nil {
		return
	}

	p.resumed = true

	for i := range p.parts {
		switch q := &p.parts[i]; {
		case q.frame != nil:
			q.left, q.frame = q.frame.record(), nil
		case q.state == partSucceeded && q.output == 0:
			q.value = saved(q.value)
		default:
		}
	}

	p.children.save()
}

// outputOf is what the part i of p, which has succeeded, came to.
func (x *Execution) outputOf(p *progress, i int) (any, error) {
	q := &p.parts[i]
	if q.output == 0 {
		return restored(q.value)
	}

	return ParseJSON(*x.events[q.output-1].StateExitedEventDetails.Output)
}

// spoil drops the progress of the state f is at when fl is the state's own
// States.DataLimitExceeded, after which AWS runs it whole. A branch or an item
// never hands that error on: a name in the States family becomes another. A
// distributed Map runs whole after States.Runtime too, which a failure of its
// ResultWriter is not to AWS.
func (f *frame) spoil(fl *Failure) {
	p := f.progress
	if p == nil {
		return
	}

	name := fl.errorName()
	if name == statesDataLimit || name == statesRuntime && p.children != nil && !p.children.unwritten {
		f.progress = nil
	}
}

// exited notes that f has left the state it was at, with the variables the
// state assigned.
func (f *frame) exited(assigned map[string]string) {
	f.place, f.progress = placeLeft, nil

	if !f.hist.mute {
		f.at = f.hist.last
	}

	if len(assigned) > 0 && f.kept() {
		f.vars.save(assigned)
	}
}

// save notes the variables that a state assigned, which its exited event shows
// if there is one.
func (v *varStore) save(assigned map[string]string) {
	switch s := v.saved; {
	case s == nil:
		v.saved = &savedVars{texts: assigned, shared: true}
	case s.shared:
		s.texts, s.shared = maps.Clone(s.texts), false
		maps.Copy(s.texts, assigned)
	default:
		maps.Copy(s.texts, assigned)
	}

	for name := range assigned {
		value := v.inner.Value(name)
		if pyjson.ReadsBack(value) {
			delete(v.saved.values, name)

			continue
		}

		if v.saved.values == nil {
			v.saved.values = map[string]any{}
		}

		v.saved.values[name] = value
	}
}

// restore puts the variables s back.
func (v *varStore) restore(s *savedVars) error {
	if s == nil {
		return nil
	}

	v.saved = s
	v.sizes = make(map[string]int, len(s.texts))

	for name, text := range s.texts {
		value := s.values[name]
		if value == nil {
			var err error

			value, err = ParseJSON(text)
			if err != nil {
				return err
			}
		}

		v.inner.Set(name, value)
		v.sizes[name] = spacedLen(text)
		*v.stored += v.sizes[name]
	}

	return nil
}

// keep keeps what a redrive needs of x, which has ended with the root frame f.
// The frame has no program when the engine failed before it made one.
func (x *Execution) keep(f *frame) {
	if !x.cfg.Redrivable || x.status == StatusSucceeded || len(x.events) >= RedriveHistoryLimit || f.prog == nil {
		return
	}

	if x.redrive == nil {
		x.redrive = &redriveState{}
	}

	x.redrive.left = f.record()
}

// record is what a redrive needs of f, whose program has not finished, and of
// the frames under it.
func (f *frame) record() *record {
	r := &record{state: f.next, place: f.place, at: f.at, vars: f.vars.saved, progress: f.progress}

	switch {
	case f.place == placeStart:
	case f.at == 0:
		r.input, r.entered = saved(f.input), f.enteredTime()
	case !pyjson.ReadsBack(f.input):
		r.input = f.input
	default:
	}

	f.progress.save()

	return r
}

// enteredTime is when f entered the state it is at, as the context object has
// it, or "" when it is in none.
func (f *frame) enteredTime() string {
	st, ok := f.ctx.Value("State").(*Object)
	if !ok || f.place != placeEntered {
		return ""
	}

	entered, _ := st.Value("EnteredTime").(string)

	return entered
}

// Redrive starts a run that goes on with x, whose Done is closed and which
// ended short of its program, at the time given. It fails for a run that has not
// ended or was redriven.
//
// The new run has the history of x, which stays as it is for whoever still
// reads it: x adds nothing to it, so the two can share it. The map runs it
// copies, as it goes on with those that had not succeeded, and each run reads
// and changes its own under its own lock. The caller may hold a State's lock, as
// for Start: what x kept is read in the first turn.
func (x *Execution) Redrive(at time.Time) (*Execution, error) {
	x.mu.Lock()
	defer x.mu.Unlock()

	if !x.finished || x.redrive == nil || x.redrive.left == nil {
		return nil, errNothingLeft
	}

	n := newExecution(x.cfg)
	n.redrive = &redriveState{count: x.redrive.count + 1, date: at, left: x.redrive.left}
	x.redrive.left = nil
	n.events, n.opened, n.logged = x.events, x.opened, x.logged
	maps.Copy(n.mockCalls, x.mockCalls)

	runs := make([]MapRun, len(x.mapRuns))
	n.mapRuns = make([]*MapRun, len(x.mapRuns))

	for i, r := range x.mapRuns {
		runs[i] = *r
		n.mapRuns[i] = &runs[i]
	}

	go n.turn(n.goOn)

	return n, nil
}

// goOn records ExecutionRedriven after the last event of the history and
// goes on with what the run before left.
func (x *Execution) goOn() {
	f := x.open()
	r := x.redrive
	left := r.left
	r.left = nil

	last := int64(len(x.events))
	f.hist = histCtx{source: last, last: last}

	x.addEvent(&f.hist, "ExecutionRedriven", func(ev *sfnapi.HistoryEvent) {
		//nolint:gosec // G115: a history has room for fewer than 25,000 redrives.
		ev.ExecutionRedrivenEventDetails = &sfnapi.ExecutionRedrivenEventDetails{RedriveCount: new(int32(r.count))}
	}, false)
	r.event = f.hist.last

	x.startTimeout()
	f.restore(left)
	x.resume(f)
}

// restore puts f where r says a frame of its program was. The input stays that
// f was opened with when the program had not begun.
func (f *frame) restore(r *record) {
	f.next, f.place, f.at, f.progress = r.state, r.place, r.at, r.progress

	err := f.vars.restore(r.vars)
	if err == nil && r.place != placeStart {
		err = f.restoreInput(r)
	}

	if err != nil {
		f.fail(runtimeFailure(err))
	}
}

// restoreInput puts f in the state it was in, or before the one it had come to,
// with its input.
func (f *frame) restoreInput(r *record) error {
	entered := r.entered
	input := r.input

	if r.at != 0 {
		ev := f.x.events[r.at-1]
		entered = isoNow(ev.Timestamp.UTC())

		switch {
		case input != nil:
		case r.place == placeEntered:
			input = savedText(*ev.StateEnteredEventDetails.Input)
		default:
			input = savedText(*ev.StateExitedEventDetails.Output)
		}
	}

	if r.place == placeEntered {
		// AWS: "Reenters the Fail state and fails again."
		f.resumed = f.prog.States[r.state].Type != typeFail
		f.ctx.Set("State", obj("EnteredTime", entered, "Name", r.state))
	}

	var err error

	f.input, err = restored(input)

	return err
}

// follows is the event h is at as the cause of a failure names it: what the
// state f is at does first after a redrive follows ExecutionRedriven, and the
// state was entered before that.
func (f *frame) follows(h *histCtx) int64 {
	if r := f.x.redrive; r != nil && r.event != 0 && h.source == r.event && f.at != 0 {
		return f.at
	}

	return h.source
}
