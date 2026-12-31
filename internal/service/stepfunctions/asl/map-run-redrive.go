package asl

import (
	"slices"
	"strings"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/pyjson"
)

// A redrive goes on with the map run of a distributed Map state: the child
// executions that did not succeed run again, those of type EXPRESS from the
// start and those of type STANDARD from the state they were at. The history has
// nothing of a child, so what an ended execution keeps of them is text made for
// it, once, when the execution ends. Until then a map run only notes what has
// become of each child.

// maxMapRunRedrives is how often AWS redrives a map run.
const maxMapRunRedrives = 1000

// childProgress is how far a map run has come. Its methods do nothing on a nil
// childProgress, which is that of an execution that cannot be redriven.
type childProgress struct {
	// run hands out the children. It is nil in what an ended execution keeps.
	run *mapRun
	// states are what has become of the children, in the order of the items or
	// the batches, nil until they are handed out.
	states []partState
	// left are the records of the children of type STANDARD that ended short of
	// their program, by their place.
	left map[int]*record
	// whole is set once every child has ended with no more failures than the
	// state tolerates, after which none runs again, and unwritten when the
	// ResultWriter failed then.
	whole, unwritten bool

	// The rest is what run knows, kept once the execution has ended: the place
	// of the map run among those of the execution, its threshold, the number of
	// items in its dataset and in each batch, and the results.
	place     int
	tolerated toleranceDecl
	total     int64
	sizes     []int64
	results   savedList
	// items are what an ItemReader read, of the children that are to run, and
	// batch, when they are batches, one of them without its items.
	items savedList
	batch any
}

// savedList is what an ended execution keeps of a list of values: one text, and
// by their place the values whose own text does not read back.
type savedList struct {
	text   string
	values map[int]any
}

func saveList(list []any) savedList {
	var s savedList

	if !pyjson.ReadsBack(list) {
		list = slices.Clone(list)

		for i, v := range list {
			// In a list, as a value nests deeper there.
			if pyjson.ReadsBack([]any{v}) {
				continue
			}

			if s.values == nil {
				s.values = map[int]any{}
			}

			s.values[i], list[i] = v, nil
		}
	}

	s.text = strings.Clone(Compact(list))

	return s
}

// restore is the list s was made of, which s holds no more.
func (s *savedList) restore() ([]any, error) {
	v, err := ParseJSON(s.text)
	if err != nil {
		return nil, err
	}

	list, _ := v.([]any)
	for i, v := range s.values {
		list[i] = v
	}

	*s = savedList{}

	return list, nil
}

// ofChildren is the progress of the children of a distributed Map state.
func (p *progress) ofChildren() *childProgress {
	if p == nil {
		return nil
	}

	return p.children
}

// open notes that the child i runs, and returns what it was before and what is
// left of it.
func (c *childProgress) open(i int) (partState, *record) {
	if c == nil {
		return partWaiting, nil
	}

	was, left := c.states[i], c.left[i]
	c.states[i] = partOpen
	delete(c.left, i)

	return was, left
}

// ended notes that the child i, which job ran, has ended in the state s. One
// that had not begun, as its ItemSelector failed, starts afresh.
func (c *childProgress) ended(i int, job *frame, s partState) {
	if c == nil {
		return
	}

	c.states[i] = s

	if s != partFailed && s != partAborted || !job.kept() || job.place == placeStart {
		return
	}

	if c.left == nil {
		c.left = map[int]*record{}
	}

	r := job.record()
	r.events = job.hist.budget.used
	c.left[i] = r
}

// over notes the end of the map run, which err made fail.
func (c *childProgress) over(err error) {
	if c != nil {
		c.whole = err == nil
	}
}

// written notes the end of the ResultWriter, which err made fail.
func (c *childProgress) written(err error) {
	if c != nil {
		c.unwritten = err != nil
	}
}

// save makes c what an ended execution keeps. It does nothing when it did
// already, or the map run was not gone on with since.
func (c *childProgress) save() {
	if c == nil || c.run == nil {
		return
	}

	m := c.run
	c.run = nil
	c.place, c.tolerated, c.total = m.rec.place, m.tolerated, m.total

	if c.states == nil {
		return
	}

	for job, i := range m.jobs {
		c.ended(i, job, partAborted)
	}

	c.sizes, c.results = m.sizes, saveList(m.results)

	if m.st.ItemReader == nil || c.whole {
		return
	}

	for i, item := range m.items {
		if c.states[i].settled() {
			m.items[i] = nil

			continue
		}

		if batch, ok := item.(*Object); ok && m.sizes != nil {
			if c.batch == nil {
				c.batch = saved(batchLike(batch, nil))
			}

			m.items[i] = batch.Value(fieldItems)
		}
	}

	c.items = saveList(m.items)
}

// hand gives m the results and, of an ItemReader, the items the run before a
// redrive left, or notes that its children are handed out for the first time.
func (c *childProgress) hand(m *mapRun) error {
	if c.states == nil {
		c.states, m.results = make([]partState, len(m.items)), make([]any, len(m.items))

		return nil
	}

	var err error

	m.results, err = c.results.restore()
	if err != nil {
		return err
	}

	for _, s := range c.states {
		if s.settled() {
			m.closed++
		}
	}

	return nil
}

// readAgain is what the ItemReader of m read for the run before a redrive, nil
// for a child that does not run.
func (c *childProgress) readAgain() ([]any, error) {
	items, err := c.items.restore()
	if err != nil || c.batch == nil {
		return items, err
	}

	v, err := restored(c.batch)
	if err != nil {
		return nil, err
	}

	batch, _ := v.(*Object)
	c.batch = nil

	for i, item := range items {
		if item != nil {
			items[i] = batchLike(batch, item)
		}
	}

	return items, nil
}

// goOn runs what the run before a redrive left of m's map run. The items were
// evaluated again and are as many, unless an ItemReader reads them. Batches are
// made of them again before anything says that the map run goes on: when they
// are others, the state runs whole, as a new attempt with a new map run.
func (m *mapRun) goOn() {
	c := m.progress.children
	c.unwritten = false

	if m.st.ItemBatcher == nil || m.st.ItemReader != nil || c.states == nil || c.whole {
		m.redrive()

		return
	}

	m.total = int64(len(m.items))

	b, err := m.newBatcher()
	if err != nil {
		m.finish(err)

		return
	}

	m.batch(b, 0, func() {
		if slices.Equal(m.sizes, c.sizes) {
			m.redrive()

			return
		}

		m.f.progress = nil
		m.x.mapState(m.f, m.st, m.tf, m.input, m.done)
	})
}

// redrive goes on with the map run, which keeps the concurrency and the
// threshold it had.
func (m *mapRun) redrive() {
	x, c := m.x, m.progress.children
	rec := x.mapRuns[c.place]

	if rec.Redrives >= maxMapRunRedrives {
		m.finish(m.f.newFailure(m.tf, evExecutionFailed, statesRuntime, "The Map Run '"+rec.ARN+
			"' has been redriven "+itoa(maxMapRunRedrives)+" times, the most there can be."))

		return
	}

	rec.Redrives++
	rec.RedriveDate, rec.Status, rec.Stop = x.redrive.date, MapRunRunning, time.Time{}

	c.run = m
	m.rec, m.limit, m.tolerated, m.total = rec, rec.MaxConcurrency, c.tolerated, c.total
	m.going()

	x.addEvent(m.tf, "MapRunRedriven", func(ev *sfnapi.HistoryEvent) {
		ev.MapRunRedrivenEventDetails = &sfnapi.MapRunRedrivenEventDetails{
			MapRunArn: new(rec.ARN), RedriveCount: new(rec.Redrives),
		}
	}, false)

	var err error

	switch {
	case c.states == nil:
		// The ItemReader had not read, or had failed.
		m.gather()

		return
	case c.whole:
		m.results, err = c.results.restore()
		m.finish(err)

		return
	case m.st.ItemReader != nil:
		m.sizes = c.sizes
		m.items, err = c.readAgain()
	default:
	}

	if err != nil {
		m.finish(err)

		return
	}

	rec.Items.redriven()
	rec.Executions.redriven()
	m.start()
}

// redriven counts what did not succeed as waiting to run again, but for what
// cannot.
func (c *MapRunCounts) redriven() {
	c.PendingRedrive = c.Failed - c.FailuresNotRedrivable + c.Aborted
	c.Failed, c.Aborted = c.FailuresNotRedrivable, 0
}

// openChild counts the child execution idx, which job runs, and returns what the
// run before a redrive left of it, nil for one that starts afresh.
func (m *mapRun) openChild(idx int, job *frame) *record {
	was, left := m.progress.ofChildren().open(idx)

	m.rec.Items.opened(m.itemsIn(idx), was)
	m.rec.Executions.opened(1, was)

	if left != nil {
		// Its history goes on, with an event for the redrive.
		job.hist.budget.used = left.events + 1
	}

	return left
}

// failedAs is what a child execution that failed and that f ran is: lost when it
// cannot be redriven, as its history is full. One of type EXPRESS starts again.
func (f *frame) failedAs() partState {
	if f.kept() && f.hist.budget.used >= historyLimit {
		return partLost
	}

	return partFailed
}

// settle counts the children of m's map run, which has ended: those that run as
// aborted, and those that were to run again as what they were. The latter have
// not been opened since.
func (m *mapRun) settle() {
	items, executions := &m.rec.Items, &m.rec.Executions

	for _, c := range []*MapRunCounts{items, executions} {
		c.Aborted += c.Running
		c.Running = 0
	}

	if executions.PendingRedrive == 0 {
		return
	}

	states := m.progress.children.states

	for i := m.next; i < len(states); i++ {
		n := m.itemsIn(i)

		switch states[i] {
		case partFailed:
			items.Failed += n
			executions.Failed++
		case partAborted:
			items.Aborted += n
			executions.Aborted++
		default:
		}
	}

	items.PendingRedrive, executions.PendingRedrive = 0, 0
}
