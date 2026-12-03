package logs

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	logsapi "github.com/kylecannon/gostack/internal/api/logs"
)

// eventsLimit is how many events GetLogEvents and FilterLogEvents return by
// default, and at most.
const eventsLimit = 10000

// Directions of a GetLogEvents token.
const (
	forward  = "f"
	backward = "b"
)

// getToken is a GetLogEvents token: a direction and an index among the events
// in the call's time window. A forward token reads from its index on; a
// backward one reads the events before its index.
type getToken struct {
	direction string
	index     int
}

func (t getToken) String() string {
	return fmt.Sprintf("%s/%056d", t.direction, t.index)
}

// parseGetToken reads a token GetLogEvents wrote.
func parseGetToken(text string) (getToken, error) {
	direction, number, found := strings.Cut(text, "/")
	if !found || (direction != forward && direction != backward) || number == "" ||
		strings.TrimLeft(number, "0123456789") != "" {
		return getToken{}, errBadToken
	}

	index, err := strconv.Atoi(number)
	if err != nil {
		return getToken{}, errBadToken
	}

	return getToken{direction: direction, index: index}, nil
}

// startToken is where a GetLogEvents call starts: its nextToken, or the head
// or the end of the stream.
func startToken(in *logsapi.GetLogEventsInput) (getToken, error) {
	if in.NextToken != nil {
		return parseGetToken(*in.NextToken)
	}

	if isTrue(in.StartFromHead) {
		return getToken{direction: forward}, nil
	}

	return getToken{direction: backward, index: -1}, nil
}

// page returns the indexes [start, end) of the page of at most limit events
// the token reads, among count.
func (t getToken) page(count, limit int) (int, int) {
	if t.direction == forward {
		start := min(t.index, count)

		return start, min(start+limit, count)
	}

	end := count
	if t.index >= 0 {
		end = min(t.index, count)
	}

	return max(0, end-limit), end
}

// GetLogEvents reads one stream's events in timestamp order, a page at a time
// from the start (startFromHead) or from the end, between startTime and the
// endTime it excludes.
func (p *Provider) GetLogEvents(
	ctx context.Context, in *logsapi.GetLogEventsInput,
) (*logsapi.GetLogEventsOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name, err := groupName(in.LogGroupName, in.LogGroupIdentifier, logsapi.NewInvalidParameterException(nameAndARN))
	if err != nil {
		return nil, err
	}

	if in.LogStreamName == nil {
		return nil, missing("logStreamName")
	}

	err = in.Validate()
	if err != nil {
		return nil, err
	}

	from, err := startToken(in)
	if err != nil {
		return nil, err
	}

	limit := eventsLimit
	if in.Limit != nil {
		limit = int(*in.Limit)
	}

	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	s, err := c.state.lookupStream(name, *in.LogStreamName)
	if err != nil {
		return nil, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	lo, hi := s.window(in.StartTime, in.EndTime)
	start, end := from.page(hi-lo, limit)

	out := &logsapi.GetLogEventsOutput{
		Events:            make([]logsapi.OutputLogEvent, 0, end-start),
		NextForwardToken:  new(getToken{direction: forward, index: end}.String()),
		NextBackwardToken: new(getToken{direction: backward, index: start}.String()),
	}

	for i := lo + start; i < lo+end; i++ {
		e := &s.events[i]
		out.Events = append(out.Events, logsapi.OutputLogEvent{
			Timestamp: new(e.Timestamp), Message: new(e.Message), IngestionTime: new(e.Ingestion),
		})
	}

	return out, nil
}
