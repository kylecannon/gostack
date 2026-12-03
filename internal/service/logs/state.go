package logs

import (
	"cmp"
	"slices"
	"sync"
	"sync/atomic"
)

// classStandard is the log group class a group is created in when the request
// names none.
const classStandard = "STANDARD"

// event is one stored log event.
type event struct {
	// Timestamp is the event's own time, in milliseconds since the epoch.
	Timestamp int64 `json:"t"`
	// Ingestion is when PutLogEvents stored it, in milliseconds.
	Ingestion int64 `json:"i"`
	// Seq orders the events of a group that share a timestamp, in the order
	// they were stored, and is the event's eventId. No two events of a group
	// have the same Seq.
	Seq uint64 `json:"s"`
	// Message is the event's text.
	Message string `json:"m"`
}

// before reports whether e sorts before (timestamp, seq): the order of a
// stream's events and of FilterLogEvents' answer.
func (e *event) before(timestamp int64, seq uint64) bool {
	return e.Timestamp < timestamp || (e.Timestamp == timestamp && e.Seq < seq)
}

// stream is one log stream. Its own lock guards its events, so writes to
// different streams of a group run at once.
type stream struct {
	name    string
	created int64

	mu sync.RWMutex
	// events are in (Timestamp, Seq) order. A put appends to the slice or, when
	// a batch is older than the newest event, builds a new slice with it merged
	// in: an element is never written once a reader can hold the slice, so a
	// snapshot may keep the slice it read under the lock after releasing it.
	events []event
	// uploads counts the PutLogEvents calls that reached the stream, the
	// uploadSequenceToken.
	uploads int64
	// lastIngestion is the ingestion time of the latest put, 0 before any.
	lastIngestion int64
	// storedBytes is the length of every message stored, as LocalStack counts
	// it. It is read without the lock by DescribeLogGroups.
	storedBytes atomic.Int64
}

// insert stores batch, which is in timestamp order and already numbered with
// Seq values above every event of the stream, at its place. The caller holds
// the stream's lock.
func (s *stream) insert(batch []event) {
	n := len(s.events)
	if n == 0 || !batch[0].before(s.events[n-1].Timestamp, s.events[n-1].Seq) {
		s.events = append(s.events, batch...)

		return
	}

	// The batch goes after every event with its first timestamp or an older
	// one, since its Seq values are above theirs.
	at, _ := slices.BinarySearchFunc(s.events, batch[0].Timestamp+1, func(e event, t int64) int {
		return cmp.Compare(e.Timestamp, t)
	})

	merged := make([]event, 0, n+len(batch))
	merged = append(merged, s.events[:at]...)

	tail := s.events[at:]
	for len(tail) > 0 && len(batch) > 0 {
		if batch[0].before(tail[0].Timestamp, tail[0].Seq) {
			merged = append(merged, batch[0])
			batch = batch[1:]
		} else {
			merged = append(merged, tail[0])
			tail = tail[1:]
		}
	}

	merged = append(merged, tail...)
	merged = append(merged, batch...)
	s.events = merged
}

// between returns the events with startTime <= t < endTime, read under the
// stream's lock. The slice stays valid after it: a put never writes an element
// a reader can see.
func (s *stream) between(startTime, endTime *int64) []event {
	s.mu.RLock()
	defer s.mu.RUnlock()

	lo, hi := s.window(startTime, endTime)

	return s.events[lo:hi]
}

// window returns the indexes [lo, hi) of the events with startTime <= t <
// endTime. A nil bound is open.
func (s *stream) window(startTime, endTime *int64) (int, int) {
	lo, hi := 0, len(s.events)

	if startTime != nil {
		lo, _ = slices.BinarySearchFunc(s.events, *startTime, func(e event, t int64) int {
			return cmp.Compare(e.Timestamp, t)
		})
	}

	if endTime != nil {
		hi, _ = slices.BinarySearchFunc(s.events, *endTime, func(e event, t int64) int {
			return cmp.Compare(e.Timestamp, t)
		})
	}

	return lo, max(lo, hi)
}

// group is one log group. Its fields other than nextSeq and its streams'
// events change only under the State's lock held for writing.
type group struct {
	name      string
	created   int64
	retention *int32
	kmsKeyID  *string
	class     string
	tags      map[string]string
	streams   map[string]*stream
	// nextSeq is the Seq the next stored event of the group takes.
	nextSeq atomic.Uint64
}

// storedBytes is the sum of the group's streams' stored bytes. The caller
// holds the State's lock.
func (g *group) storedBytes() int64 {
	var total int64
	for _, s := range g.streams {
		total += s.storedBytes.Load()
	}

	return total
}

// State is the log groups of one account and region. Its lock guards the
// groups and their streams maps; a put holds it for reading and takes the
// stream's own lock, so the lock order is State, then stream.
type State struct {
	mu     sync.RWMutex
	groups map[string]*group
}

func newState(string, string) *State {
	return &State{groups: map[string]*group{}}
}

// reset empties the State in place.
func (s *State) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.groups = map[string]*group{}
}
