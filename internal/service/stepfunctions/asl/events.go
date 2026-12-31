package asl

import (
	"cmp"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
)

// HistoryPage names a page of an execution's events: Size of them, or as many
// as are left when Size is 0 or more than that, from the event whose id is From
// towards the last one, or towards the first when Reverse is set. A From of 0
// is the end the history starts at in that order.
type HistoryPage struct {
	From    int64
	Size    int
	Reverse bool
}

// Events returns the events of the page p of what is recorded so far, and the id
// of the event the next page starts at, 0 when none is left. It reports false
// when no event has the id p starts at. An event keeps its id and the history
// only grows, so the pages read while the execution runs fit together.
func (x *Execution) Events(p HistoryPage) ([]*sfnapi.HistoryEvent, int64, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()

	last := int64(len(x.events))
	if p.From < 0 || p.From > last {
		return nil, 0, false
	}

	from, step := cmp.Or(p.From, 1), int64(1)
	left := last - from + 1

	if p.Reverse {
		from, step = cmp.Or(p.From, last), -1
		left = from
	}

	size := left
	if p.Size > 0 {
		size = min(size, int64(p.Size))
	}

	events := make([]*sfnapi.HistoryEvent, size)
	for i := range events {
		events[i] = x.events[from-1+step*int64(i)]
	}

	if size == left {
		return events, 0, true
	}

	return events, from + step*size, true
}
