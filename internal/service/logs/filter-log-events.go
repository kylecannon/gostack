package logs

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	logsapi "github.com/kylecannon/gostack/internal/api/logs"
)

// filterCursor is where a FilterLogEvents page ends: the timestamp and Seq of
// the last event it returned. The next page starts after it.
type filterCursor struct {
	timestamp int64
	seq       uint64
}

func (c filterCursor) String() string {
	return strconv.FormatInt(c.timestamp, 10) + "/" + strconv.FormatUint(c.seq, 10)
}

// parseFilterCursor reads a token FilterLogEvents wrote.
func parseFilterCursor(text string) (filterCursor, error) {
	timestamp, seq, found := strings.Cut(text, "/")
	if !found {
		return filterCursor{}, errBadToken
	}

	t, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return filterCursor{}, errBadToken
	}

	s, err := strconv.ParseUint(seq, 10, 64)
	if err != nil {
		return filterCursor{}, errBadToken
	}

	return filterCursor{timestamp: t, seq: s}, nil
}

// source is the part of one stream's events a FilterLogEvents call reads.
type source struct {
	name   string
	events []event
}

// FilterLogEvents reads the events of a group's streams that match a filter
// pattern, merged in timestamp order, between startTime and endTime, both
// included.
func (p *Provider) FilterLogEvents(
	ctx context.Context, in *logsapi.FilterLogEventsInput,
) (*logsapi.FilterLogEventsOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name, err := groupName(in.LogGroupName, in.LogGroupIdentifier, logsapi.NewInvalidParameterException(nameAndARN))
	if err != nil {
		return nil, err
	}

	err = in.Validate()
	if err != nil {
		return nil, err
	}

	err = refuseEmpty("logStreamNames", slices.Values(in.LogStreamNames))
	if err != nil {
		return nil, err
	}

	if len(in.LogStreamNames) > 0 && in.LogStreamNamePrefix != nil {
		return nil, logsapi.NewInvalidParameterException(
			"Cannot specify both logStreamNames and logStreamNamePrefix.")
	}

	var after *filterCursor

	if in.NextToken != nil {
		cursor, parseErr := parseFilterCursor(*in.NextToken)
		if parseErr != nil {
			return nil, parseErr
		}

		after = &cursor
	}

	limit := eventsLimit
	if in.Limit != nil {
		limit = int(*in.Limit)
	}

	sources, err := c.state.sources(name, in, after)
	if err != nil {
		return nil, err
	}

	return mergeSources(ctx, sources, compilePattern(deref(in.FilterPattern)), limit)
}

// The merge looks at the request's context once it has scanned ctxCheckBytes
// of messages since the last look, each event counting at least ctxEventBytes,
// so a run of small events is checked every 256 and a large one after itself.
// One match is not interrupted: maxPatternInst bounds what it costs a byte.
const (
	ctxCheckBytes = 64 << 10
	ctxEventBytes = 256
)

// mergeSources returns the first limit events of the sources that match, in
// (timestamp, Seq) order, with the token of the next page when more match. It
// keeps the sources in a binary heap by their next event, so an event costs a
// log of the streams, not a pass over them.
//
// It stops with the context's error once the caller has gone: matching a
// pattern costs time per byte of every message, and a request whose client
// disconnected would otherwise run to the end of the group.
func mergeSources(
	ctx context.Context, sources []source, match matcher, limit int,
) (*logsapi.FilterLogEventsOutput, error) {
	// searchedLogStreams is the empty list the API reference has documented
	// since 2020.
	out := &logsapi.FilterLogEventsOutput{
		Events: []logsapi.FilteredLogEvent{}, SearchedLogStreams: []logsapi.SearchedLogStream{},
	}

	heads := make([]*source, 0, len(sources))
	for i := range sources {
		if len(sources[i].events) > 0 {
			heads = append(heads, &sources[i])
		}
	}

	// Heapify from the bottom up; sifting a leaf returns at once.
	for i := range slices.Backward(heads) {
		siftDown(heads, i)
	}

	for sinceCheck := ctxCheckBytes; len(heads) > 0; {
		if sinceCheck >= ctxCheckBytes {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("filter log events: %w", ctx.Err())
			}

			sinceCheck = 0
		}

		top := heads[0]
		e := &top.events[0]

		if top.events = top.events[1:]; len(top.events) == 0 {
			last := len(heads) - 1
			heads[0], heads = heads[last], heads[:last]
		}

		siftDown(heads, 0)

		sinceCheck += max(len(e.Message), ctxEventBytes)

		if !match(e.Message) {
			continue
		}

		if len(out.Events) == limit {
			last := out.Events[limit-1]
			seq, _ := strconv.ParseUint(*last.EventId, 10, 64)
			out.NextToken = new(filterCursor{timestamp: *last.Timestamp, seq: seq}.String())

			return out, nil
		}

		out.Events = append(out.Events, logsapi.FilteredLogEvent{
			LogStreamName: new(top.name),
			Timestamp:     new(e.Timestamp),
			Message:       new(e.Message),
			IngestionTime: new(e.Ingestion),
			EventId:       new(strconv.FormatUint(e.Seq, 10)),
		})
	}

	return out, nil
}

// siftDown restores the heap order of heads below i: each source's next
// event comes before those of its two children.
func siftDown(heads []*source, i int) {
	for {
		least := i

		for _, child := range [2]int{2*i + 1, 2*i + 2} {
			if child < len(heads) && heads[child].precedes(heads[least]) {
				least = child
			}
		}

		if least == i {
			return
		}

		heads[i], heads[least] = heads[least], heads[i]
		i = least
	}
}

// precedes reports whether s's next event comes before o's.
func (s *source) precedes(o *source) bool {
	next := &o.events[0]

	return s.events[0].before(next.Timestamp, next.Seq)
}

// sources returns, for each stream of the group that the call names, its
// events in the call's time window after the cursor. The slices are read under
// the stream's lock and stay valid after it: a put never writes an element a
// reader can see.
func (s *State) sources(groupName string, in *logsapi.FilterLogEventsInput, after *filterCursor) ([]source, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	g, err := s.lookupGroup(groupName)
	if err != nil {
		return nil, err
	}

	// A name given twice is read once.
	names := slices.Compact(slices.Sorted(slices.Values(in.LogStreamNames)))
	if len(names) == 0 {
		prefix := deref(in.LogStreamNamePrefix)
		for _, name := range slices.Sorted(maps.Keys(g.streams)) {
			if strings.HasPrefix(name, prefix) {
				names = append(names, name)
			}
		}
	}

	var end *int64
	if in.EndTime != nil && *in.EndTime < math.MaxInt64 {
		end = new(*in.EndTime + 1)
	}

	sources := make([]source, 0, len(names))

	for _, name := range names {
		st := g.streams[name]
		if st == nil {
			continue
		}

		events := st.between(in.StartTime, end)

		if after != nil {
			skip, _ := slices.BinarySearchFunc(events, *after, func(e event, c filterCursor) int {
				if e.Timestamp != c.timestamp {
					return cmp.Compare(e.Timestamp, c.timestamp)
				}

				// An event at the cursor sorts before it, so the search lands
				// after it.
				if e.Seq <= c.seq {
					return -1
				}

				return 1
			})
			events = events[skip:]
		}

		sources = append(sources, source{name: name, events: events})
	}

	return sources, nil
}
