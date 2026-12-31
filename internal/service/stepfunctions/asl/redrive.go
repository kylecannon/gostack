package asl

import (
	"errors"
	"maps"
	"math"
	"time"
	"unicode/utf8"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/pyjson"
)

// A redrive goes on with an execution that failed, timed out or was stopped.
// The run that ended stays ended. Redrive makes a new one, which takes over its
// history and what it kept: a record of each frame that had not finished. A
// record names events rather than holding values, since the history has every
// input, output and variable as text.
//
// What a record is made of is kept up while the execution runs, because a
// frame that ends is detached from its parent, and a Parallel or Map state that
// fails cancels the others: frame.at and savedVars change where a state is
// entered and exited, and frame.progress is set where an attempt starts.

// RedriveHistoryLimit is how many events the history of an execution holds that
// has no room for a redrive: ExecutionRedriven and one event more.
const RedriveHistoryLimit = historyLimit - 1

// ErrDistributedMap is the error of a redrive of an execution that ended in a
// distributed Map state, whose items this package cannot go on with.
var ErrDistributedMap = errors.New("the execution ended in a distributed Map state")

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
	// distributed is set when the run ended in a distributed Map state.
	distributed bool
}

// record is what an execution that ended short of its program keeps of a frame
// whose program had not finished.
type record struct {
	// state is the state the frame was at.
	state string
	// at is the event that holds the input of state as text: its entered
	// event, or the exited event of the state before when it was not entered
	// yet. It is 0 for a program that had not begun.
	at int64
	// input is the input of state when the text does not read back as it, nil
	// when it does.
	input any
	vars  *savedVars
	// progress is how far state had come, nil when it is no Parallel or inline
	// Map state or has to run whole.
	progress *progress
}

// savedVars are the variables of a frame as its exited events left them. What
// a state assigned that failed after it is not among them: the state runs
// again, and reads what it read the first time.
type savedVars struct {
	// texts are the variables as text, the strings of the exited events.
	texts map[string]string
	// shared is set while texts is the map of the one event that assigned
	// variables, which must not change.
	shared bool
	// values are the variables whose text does not read back as their value.
	values map[string]any
}

// progress is how far one attempt of a Parallel or an inline Map state has
// come. Its methods do nothing on a nil progress, which is that of an
// execution that cannot be redriven.
type progress struct {
	// size is how many branches or items the attempt has.
	size int
	// parts are its branches, or its items up to the last one opened.
	parts []part
	// resumed is set until the attempt that goes on from it starts.
	resumed bool
}

// part is a branch of a Parallel state or an item of an inline Map state. One
// that is all zero has not started.
type part struct {
	// frame runs the part, nil before it starts and once it has succeeded.
	frame *frame
	// left is what the run before a redrive left of the part, nil once a frame
	// goes on with it.
	left *record
	// output is the exited event that holds the part's output, 0 until it has
	// succeeded, and value the output when the text does not read back as it.
	output int64
	value  any
}

// kept reports whether f keeps what a redrive needs.
func (f *frame) kept() bool { return f.x.cfg.Redrivable && !f.hist.mute }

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
		p.parts = append(p.parts, part{})
	}

	q := &p.parts[i]
	left := q.left
	q.frame, q.left = c, nil

	return left
}

// ended notes the end of c, which ran the part i. A frame that a stop or a
// timeout cut short has not reached the end of its program.
func (p *progress) ended(i int, c *frame) {
	if p == nil || c.status != frameEnded {
		return
	}

	p.parts[i] = part{output: c.at}
	if !readsBack(c.input) {
		p.parts[i].value = c.input
	}
}

// has reports whether the part i has succeeded.
func (p *progress) has(i int) bool {
	return p != nil && i < len(p.parts) && p.parts[i].output != 0
}

// outputOf is what the part i of p, which has succeeded, came to.
func (x *Execution) outputOf(p *progress, i int) (any, error) {
	q := &p.parts[i]
	if q.value != nil {
		return clone(q.value), nil
	}

	return ParseJSON(*x.events[q.output-1].StateExitedEventDetails.Output)
}

// spoil drops the progress of the state f is at when fl is the state's own
// States.DataLimitExceeded, after which AWS runs it whole. A branch or an item
// never hands that error on: a name in the States family becomes another.
func (f *frame) spoil(fl *Failure) {
	if fl.errorName() == statesDataLimit {
		f.progress = nil
	}
}

// exited notes that f has left the state it was at, with the variables the
// state assigned.
func (f *frame) exited(assigned map[string]string) {
	if f.hist.mute {
		return
	}

	f.at, f.progress = f.hist.last, nil

	if len(assigned) > 0 && f.kept() {
		f.vars.save(assigned)
	}
}

// save notes the variables that an exited event shows.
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
		if readsBack(value) {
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

// maxReadDepth is how deeply a value may nest for ParseJSON to read its text.
const maxReadDepth = pyjson.MaxDepth

// readsBack reports whether ParseJSON makes v again of the text Compact makes
// of it. It does of all but a float with no JSON form, a string that is not
// UTF-8 and a value nested too deeply, all of which a state can make.
func readsBack(v any) bool { return readsBackFrom(v, 0) }

func readsBackFrom(v any, depth int) bool {
	if depth > maxReadDepth {
		return false
	}

	switch t := v.(type) {
	case float64:
		return !math.IsInf(t, 0) && !math.IsNaN(t)
	case string:
		return utf8.ValidString(t)
	case []any:
		for _, item := range t {
			if !readsBackFrom(item, depth+1) {
				return false
			}
		}
	case *Object:
		for _, k := range t.Keys() {
			if !utf8.ValidString(k) || !readsBackFrom(t.Value(k), depth+1) {
				return false
			}
		}
	default:
	}

	return true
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
// the frames under it. It notes a distributed Map state among them.
func (f *frame) record() *record {
	r := &record{state: f.next, at: f.at, vars: f.vars.saved, progress: f.progress}

	if f.at != 0 {
		if !readsBack(f.input) {
			r.input = f.input
		}

		st := f.prog.States[f.next]
		if st != nil && st.Distributed && f.x.events[f.at-1].StateEnteredEventDetails != nil {
			f.x.redrive.distributed = true
		}
	}

	if p := f.progress; p != nil {
		p.resumed = true

		for i := range p.parts {
			if c := p.parts[i].frame; c != nil {
				p.parts[i].left, p.parts[i].frame = c.record(), nil
			}
		}
	}

	return r
}

// Redrive starts a run that goes on with x, whose Done is closed and which
// ended short of its program, at the time given. It fails with
// ErrDistributedMap when x ended in a distributed Map state, and for a run that
// has not ended or was redriven.
//
// The new run has the history of x, which stays as it is for whoever still
// reads it: x adds nothing to it, so the two can share it. The caller may hold
// a State's lock, as for Start: what x kept is read in the first turn.
func (x *Execution) Redrive(at time.Time) (*Execution, error) {
	x.mu.Lock()
	defer x.mu.Unlock()

	switch {
	case !x.finished || x.redrive == nil || x.redrive.left == nil:
		return nil, errNothingLeft
	case x.redrive.distributed:
		return nil, ErrDistributedMap
	}

	n := newExecution(x.cfg)
	n.redrive = &redriveState{count: x.redrive.count + 1, date: at, left: x.redrive.left}
	x.redrive.left = nil
	n.events, n.mapRuns, n.opened, n.logged = x.events, x.mapRuns, x.opened, x.logged
	maps.Copy(n.mockCalls, x.mockCalls)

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
	f.next, f.at, f.progress = r.state, r.at, r.progress

	err := f.vars.restore(r.vars)
	if err == nil && r.at != 0 {
		err = f.restoreInput(r)
	}

	if err != nil {
		f.fail(runtimeFailure(err))
	}
}

func (f *frame) restoreInput(r *record) error {
	var text string

	ev := f.x.events[r.at-1]
	if d := ev.StateEnteredEventDetails; d != nil {
		text = *d.Input
		// AWS: "Reenters the Fail state and fails again."
		f.resumed = f.prog.States[r.state].Type != typeFail
	} else {
		text = *ev.StateExitedEventDetails.Output
	}

	f.input = r.input
	if f.input != nil {
		return nil
	}

	var err error

	f.input, err = ParseJSON(text)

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
