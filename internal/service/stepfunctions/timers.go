package stepfunctions

import (
	"container/heap"
	"sync"
	"time"
)

// timers are the Wait and Retry timers of every execution: a heap ordered by
// deadline and one time.Timer armed for the earliest, so no goroutine waits
// while nothing is due. Each due callback runs on a goroutine of its own. They
// read the wall clock, never the provider's, so that a deadline and the timer
// armed for it agree.
type timers struct {
	mu      sync.Mutex
	entries timerHeap
	timer   *time.Timer
	// armedFor is the deadline timer is set for, zero when it is not set.
	armedFor time.Time
	// closed is set by close: no callback runs after it.
	closed bool
}

type timerEntry struct {
	deadline time.Time
	fn       func()
	index    int
}

type timerHeap []*timerEntry

func (h *timerHeap) Len() int           { return len(*h) }
func (h *timerHeap) Less(i, j int) bool { return (*h)[i].deadline.Before((*h)[j].deadline) }

func (h *timerHeap) Swap(i, j int) {
	s := *h
	s[i], s[j] = s[j], s[i]
	s[i].index, s[j].index = i, j
}

func (h *timerHeap) Push(x any) {
	e, _ := x.(*timerEntry)
	e.index = len(*h)
	*h = append(*h, e)
}

func (h *timerHeap) Pop() any {
	old := *h
	e := old[len(old)-1]
	old[len(old)-1] = nil
	e.index = -1
	*h = old[:len(old)-1]

	return e
}

// After calls fn once d has passed, unless the returned function is called
// first.
func (t *timers) After(d time.Duration, fn func()) func() {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return func() {}
	}

	e := &timerEntry{deadline: time.Now().Add(d), fn: fn}
	heap.Push(&t.entries, e)
	t.arm()

	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()

		if e.index >= 0 {
			heap.Remove(&t.entries, e.index)
			t.arm()
		}
	}
}

// arm sets the timer for the earliest deadline, or stops it when there is
// none. The caller holds the lock.
func (t *timers) arm() {
	if len(t.entries) == 0 {
		if t.timer != nil && !t.armedFor.IsZero() {
			t.timer.Stop()
		}

		t.armedFor = time.Time{}

		return
	}

	next := t.entries[0].deadline
	if !t.armedFor.IsZero() && t.armedFor.Equal(next) {
		return
	}

	wait := max(time.Until(next), 0)

	if t.timer == nil {
		t.timer = time.AfterFunc(wait, t.fire)
	} else {
		t.timer.Reset(wait)
	}

	t.armedFor = next
}

// close drops every pending callback and stops the timer for good.
func (t *timers) close() {
	t.mu.Lock()
	defer t.mu.Unlock()

	t.closed = true

	// A cancel called afterwards finds its entry gone.
	for _, e := range t.entries {
		e.index = -1
	}

	t.entries = nil
	t.arm()
}

// fire runs every callback that is due and arms the timer for the next.
func (t *timers) fire() {
	t.mu.Lock()

	if t.closed {
		t.mu.Unlock()

		return
	}

	t.armedFor = time.Time{}
	now := time.Now()

	var due []func()

	for len(t.entries) > 0 && !t.entries[0].deadline.After(now) {
		e, _ := heap.Pop(&t.entries).(*timerEntry)
		due = append(due, e.fn)
	}

	t.arm()
	t.mu.Unlock()

	for _, fn := range due {
		go fn()
	}
}
