package logs

import (
	"cmp"
	"context"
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

	return mergeSources(sources, compilePattern(deref(in.FilterPattern)), limit), nil
}

// mergeSources returns the first limit events of the sources that match, in
// (timestamp, Seq) order, with the token of the next page when more match.
func mergeSources(sources []source, match matcher, limit int) *logsapi.FilterLogEventsOutput {
	out := &logsapi.FilterLogEventsOutput{Events: []logsapi.FilteredLogEvent{}}

	for {
		at := -1

		for i := range sources {
			if len(sources[i].events) == 0 {
				continue
			}

			if at < 0 || sources[i].events[0].before(sources[at].events[0].Timestamp, sources[at].events[0].Seq) {
				at = i
			}
		}

		if at < 0 {
			return out
		}

		e := &sources[at].events[0]
		sources[at].events = sources[at].events[1:]

		if !match(e.Message) {
			continue
		}

		if len(out.Events) == limit {
			last := out.Events[limit-1]
			seq, _ := strconv.ParseUint(*last.EventId, 10, 64)
			out.NextToken = new(filterCursor{timestamp: *last.Timestamp, seq: seq}.String())

			return out
		}

		out.Events = append(out.Events, logsapi.FilteredLogEvent{
			LogStreamName: new(sources[at].name),
			Timestamp:     new(e.Timestamp),
			Message:       new(e.Message),
			IngestionTime: new(e.Ingestion),
			EventId:       new(strconv.FormatUint(e.Seq, 10)),
		})
	}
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

	names := in.LogStreamNames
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

		st.mu.RLock()
		lo, hi := st.window(in.StartTime, end)
		events := st.events[lo:hi]
		st.mu.RUnlock()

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
