package asl

import (
	"errors"
	"strconv"
	"strings"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
)

// mapRun is one attempt of a Map state: its items handed out to workers, each
// a frame that runs one item at a time. rec is the record of a distributed
// Map state's run, nil for an inline one.
type mapRun struct {
	x       *Execution
	f       *frame
	st      *State
	tf      *histCtx
	input   any
	items   []any
	results []any
	next    int
	closed  int
	// jobs are the items that run, each by the frame that runs it.
	jobs map[*frame]int
	rec  *MapRun
	done func(any, error)
	// limit is the MaxConcurrency, 0 for none. UpdateMapRun changes it.
	limit int64
	// started is set once the items are handed out: before that an ItemBatcher
	// may still be making them. over is set once the run has ended.
	started, over bool
	// workers is how many workers hand out items, one that waits for its turn
	// and holds no item included. It is right while an item is left to open:
	// after that no worker is started or sent away, and nothing reads it.
	workers int
	// tolerated is the failure threshold of a distributed Map state, its
	// paths read, and total how many items its dataset has.
	tolerated toleranceDecl
	total     int64
	// sizes are the numbers of items in the batches an ItemBatcher made of
	// them, nil without one.
	sizes []int64
	// progress is how far the attempt has come, nil when nothing keeps it. The
	// items it says are settled are not opened.
	progress *progress
}

type mapWorker struct {
	hist histCtx
}

func (x *Execution) mapState(f *frame, st *State, tf *histCtx, input any, done func(any, error)) {
	maxConcurrency, err := f.maxConcurrency(st, tf, input)
	if err != nil {
		done(nil, err)

		return
	}

	// LocalStack reads the tolerated failures after MapStateStarted, in a
	// frame opened before it, so a failure there follows the entered event.
	tol := tf.child()

	var items []any

	if st.ItemReader == nil {
		items, err = f.mapItems(st, tf, input)
		if err != nil {
			done(nil, err)

			return
		}
	}

	m := &mapRun{
		x: x, f: f, st: st, tf: tf, input: input, items: items, jobs: map[*frame]int{}, done: done,
		limit: maxConcurrency,
	}

	if f.goesOn(len(items)) {
		m.progress = f.progress

		if st.Distributed {
			m.goOn()

			return
		}
	} else {
		m.stateStarted()
	}

	count, percentage, err := f.tolerance(st, &tol, input)
	if err != nil {
		done(nil, err)

		return
	}

	m.tolerated = st.tolerance
	m.tolerated.count, m.tolerated.percentage = count, percentage

	switch {
	case st.Distributed:
		m.distribute()
	case st.ItemReader != nil:
		done(nil, typeError("object of type 'NoneType' has no len()"))
	default:
		m.start()
	}
}

// stateStarted records the start of an attempt that no redrive goes on with,
// and gives it a progress of its own. That of a distributed Map comes with its
// map run.
func (m *mapRun) stateStarted() {
	m.x.addEvent(m.tf, "MapStateStarted", func(ev *sfnapi.HistoryEvent) {
		//nolint:gosec // G115: the items came from a state input under 256 KiB.
		ev.MapStateStartedEventDetails = &sfnapi.MapStateStartedEventDetails{Length: new(int32(len(m.items)))}
	}, false)

	if !m.st.Distributed {
		m.progress = m.f.newProgress(len(m.items), 0)
	}

	m.f.progress = m.progress
}

// start hands m's items out to its workers.
func (m *mapRun) start() {
	m.started = true

	err := m.takeResults()

	switch {
	case err != nil:
		m.finish(err)
	case m.rec != nil && m.intolerable():
		// Only after a redrive: the children that failed for good are too many.
		m.finish(m.exceeded())
	case m.closed == len(m.items):
		m.finish(nil)
	default:
		m.skip()
		m.fill()
	}
}

// takeResults makes room for the results, with those the run before a redrive
// left.
func (m *mapRun) takeResults() error {
	if c := m.progress.ofChildren(); c != nil {
		return c.hand(m)
	}

	m.results = make([]any, len(m.items))

	for i := range m.items {
		if !m.progress.settled(i) {
			continue
		}

		out, err := m.x.outputOf(m.progress, i)
		if err != nil {
			return err
		}

		m.results[i] = out
		m.closed++
	}

	return nil
}

// skip moves on to the next item that is to run.
func (m *mapRun) skip() {
	for m.progress.settled(m.next) {
		m.next++
	}
}

// fill starts the workers m's limit has room for, no more of them than there
// are items to open.
func (m *mapRun) fill() {
	for range min(workerCount(len(m.items), m.limit)-m.workers, len(m.items)-m.next) {
		// After a redrive, the first worker may take the last item there is.
		if m.over || m.next >= len(m.items) {
			break
		}

		w := &mapWorker{hist: m.tf.child()}
		// An inline Map inside a distributed item keeps the mute it inherits.
		if m.rec != nil {
			w.hist.mute = true
			w.hist.forget = w.hist.forget || m.st.Express
		}

		m.workers++
		m.work(w)
	}
}

// workerCount is how many workers hand out items: MaxConcurrency of them, 0
// meaning no limit, and never more than there are items, which a larger count
// (MaxConcurrency can be any int64) would loop over for nothing.
func workerCount(items int, maxConcurrency int64) int {
	if maxConcurrency > 0 && maxConcurrency < int64(items) {
		return int(maxConcurrency)
	}

	return items
}

// mapItems is the array a Map state iterates: its input, or what ItemsPath
// finds in it, or the Items of a JSONata state.
func (f *frame) mapItems(st *State, tf *histCtx, input any) ([]any, error) {
	if st.queries != nil {
		return f.query.items(tf, st)
	}

	v := input

	if expr, ok := st.ItemsPath.expression(); ok && expr != "$" {
		found, err := f.scope(input).sample(expr)
		if err != nil {
			return nil, err
		}

		v = found
	}

	items, ok := v.([]any)
	if !ok {
		return nil, f.newFailure(tf, "EvaluationFailed", statesQueryEvalError,
			"Map state input must be an array but was: "+pyTypeName(v))
	}

	return items, nil
}

// maxConcurrency is the MaxConcurrency of a Map state, read from its path
// when it has one.
func (f *frame) maxConcurrency(st *State, tf *histCtx, input any) (int64, error) {
	if st.queries != nil {
		return f.query.count(tf, st.queries[fieldMaxConcurrency])
	}

	if st.MaxConcurrencyPath == "" {
		return st.MaxConcurrency, nil
	}

	v, err := f.scope(input).sample(st.MaxConcurrencyPath)
	if err != nil {
		return 0, err
	}

	n, ok := asInteger(v)

	switch {
	case !ok:
		text, isStr := v.(string)
		if !isStr {
			text = Compact(v)
		}

		return 0, f.newFailure(tf, evExecutionFailed, statesRuntime, "The MaxConcurrencyPath field refers to value \""+
			text+"\" which is not a valid integer: "+st.MaxConcurrencyPath)
	case n < 0:
		return 0, f.newFailure(tf, evExecutionFailed, statesRuntime,
			"Expected non-negative integer for MaxConcurrency, got '"+itoa(n)+"' instead.")
	}

	return n, nil
}

// asInteger reads v as an integer the way LocalStack's int() does for a
// MaxConcurrencyPath value: a number, or a string of digits.
func asInteger(v any) (int64, bool) {
	switch t := v.(type) {
	case int64:
		return t, true
	case float64:
		return int64(t), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(t), 10, 64)

		return n, err == nil
	default:
		return 0, false
	}
}

// work runs items on worker w until none is left, the run has failed, more
// workers than m's limit are there or a job parks; a parked job carries on when
// it ends.
func (m *mapRun) work(w *mapWorker) {
	x := m.x

	for m.live() && m.keeps(w) {
		if x.steps >= stepBudget {
			x.schedule(func() { m.work(w) })

			return
		}

		// An item counts as a step even when it fails before its first
		// state, so a run of such items still lets others in.
		x.steps++

		idx := m.next
		m.next++
		m.skip()

		job, err := m.open(w, idx)
		if err != nil {
			if !m.end(w, job, idx, err) {
				return
			}

			continue
		}

		var (
			ended  bool
			inside = true
		)

		x.run(job, func() {
			if inside {
				ended = true

				return
			}

			if !m.live() {
				return
			}

			if m.end(w, job, idx, nil) {
				m.work(w)
			}
		})

		inside = false

		if !ended {
			return
		}

		if !m.end(w, job, idx, nil) {
			return
		}
	}
}

// keeps reports whether worker w opens another item of m. It is done when none
// is left, and when UpdateMapRun lowered the limit under the workers there are:
// as many as the limit allows stay, and those open the items that are left.
func (m *mapRun) keeps(w *mapWorker) bool {
	switch {
	case m.next >= len(m.items):
		m.tf.integrate(w.hist)

		return false
	case m.limit > 0 && int64(m.workers) > m.limit:
		// Only a distributed Map gets here, whose workers record no events.
		m.workers--

		return false
	default:
		return true
	}
}

// live reports whether m still hands out items: it has not ended, and neither
// has the frame of its Map state nor the execution.
func (m *mapRun) live() bool {
	return !m.over && !m.f.cancelled && !m.x.finished
}

// open starts the job of item idx on worker w: its frame, its started event
// and its input.
func (m *mapRun) open(w *mapWorker, idx int) (*frame, error) {
	item := clone(m.items[idx])
	job := m.f.child(m.st.Processor, &w.hist, item)
	m.jobs[job] = idx
	m.x.opened++

	// An item of a distributed Map is an execution of its own: its events and
	// its variables have their own limits.
	if m.rec != nil {
		job.hist.budget = &eventBudget{}
		job.vars.stored = new(int)
	}

	var left *record

	if m.rec == nil {
		left = m.progress.open(idx, job)
	} else {
		left = m.openChild(idx, job)
	}

	if left == nil {
		m.x.addEvent(&job.hist, "MapIterationStarted", mapIterationDetails("MapIterationStarted", m.st.Name, idx), false)
	}

	job.ctx.Set("Map", mapContext(idx, item))

	// An item that had entered a state has its input. The ItemSelector failed on
	// one that had not, or it was about to begin.
	if left != nil && left.place != placeStart {
		job.restore(left)

		return job, nil
	}

	// The ItemSelector has been over the items of a batch already.
	if m.sizes == nil {
		v, err := m.itemInput(job.ctx, &job.hist, item)
		if err != nil {
			return job, err
		}

		job.input = v
	}

	return job, nil
}

// itemInput is what the state's ItemSelector, or the older Parameters, makes
// of item, whose context object is ctx, or item itself when it has neither. A
// failed expression is recorded in h.
func (m *mapRun) itemInput(ctx *Object, h *histCtx, item any) (any, error) {
	if t := m.st.queries[fieldItemSelector]; t != nil {
		return m.f.query.within(ctx).payload(h, fieldItemSelector, t)
	}

	selector := m.st.ItemSelector
	if selector == nil {
		selector = m.st.Parameters
	}

	if selector == nil {
		return item, nil
	}

	return (&scope{input: m.input, ctx: ctx, vars: m.f.vars}).template(selector)
}

// end closes the job of item idx and reports whether worker w goes on.
func (m *mapRun) end(w *mapWorker, job *frame, idx int, err error) bool {
	x := m.x
	delete(m.jobs, job)

	if m.over {
		return false
	}

	if m.rec != nil {
		return m.itemEnded(job, idx, err)
	}

	m.progress.ended(idx, job)
	failure := m.failureOf(job, err)

	typ := "MapIterationSucceeded"

	switch {
	case failure == nil:
		m.results[idx] = job.input
	case x.halt != haltNone:
		typ = evMapIterationAborted
	default:
		typ = evMapIterationFailed
	}

	x.addEvent(&job.hist, typ, mapIterationDetails(typ, m.st.Name, idx), true)
	w.hist.integrate(job.hist)

	if failure != nil {
		m.tf.integrate(w.hist)
		m.finish(failure)

		return false
	}

	m.closed++

	if m.next >= len(m.items) {
		w.hist.source = job.hist.last
		m.tf.integrate(w.hist)

		if m.closed == len(m.items) {
			m.finish(nil)
		}

		return false
	}

	return true
}

// failureOf is what ends the run when job closes: err, the job's failure or
// the stop of the execution. It is nil when the job succeeded.
func (m *mapRun) failureOf(job *frame, err error) error {
	switch {
	case err != nil && !errors.Is(err, errStopped):
		return err
	case job.status == frameFailed:
		return customFailure(evMapIterationFailed, job, m.st.Name, job.hist.source)
	case m.x.halt != haltNone:
		return m.aborted()
	default:
		return nil
	}
}

// finish ends the attempt with the results, or with err.
func (m *mapRun) finish(err error) {
	if m.over {
		return
	}

	m.over = true

	for job := range m.jobs {
		job.cancel()
	}

	m.f.onCancel = nil

	out := any(m.results)

	if m.rec != nil {
		delete(m.x.going, m.rec.ARN)
		// The jobs just cancelled never end.
		m.settle()
		m.runEnded(err)
		m.progress.ofChildren().noteEnd(err)

		if err == nil && m.st.ResultWriter != nil {
			out, err = m.writeResults()
			m.progress.ofChildren().noteWritten(err)
		}
	}

	if err != nil {
		m.done(nil, err)

		return
	}

	m.x.addEvent(m.tf, "MapStateSucceeded", nil, true)
	m.done(out, nil)
}
