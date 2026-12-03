package logs

import (
	"context"
	"math"
	"time"

	logsapi "github.com/kylecannon/gostack/internal/api/logs"
)

const (
	// tooOld is how far before now an event may be: older ones are rejected
	// and reported in tooOldLogEventEndIndex.
	tooOld = 14 * 24 * time.Hour
	// tooNew is how far after now an event may be: newer ones are rejected and
	// reported in tooNewLogEventStartIndex.
	tooNew = 2 * time.Hour
	// maxBatchSpan is how far apart the first and last event of one call may
	// be.
	maxBatchSpan = 24 * time.Hour
	// day is a retention day in milliseconds.
	day = int64(24 * time.Hour / time.Millisecond)
)

var (
	errOutOfOrder = logsapi.NewInvalidParameterException(
		"Log events in a single PutLogEvents request must be in chronological order.")
	errSpan = logsapi.NewInvalidParameterException(
		"The batch of log events in a single PutLogEvents request cannot span more than 24 hours.")
)

// checkEvents checks a batch as AWS does before it looks at the stream: every
// event has a timestamp and a message, in chronological order, within 24 hours
// of the first.
func checkEvents(events []logsapi.InputLogEvent) error {
	if len(events) == 0 {
		return missing("logEvents")
	}

	for i := range events {
		switch {
		case events[i].Timestamp == nil:
			return missing("logEvents.member.timestamp")
		case events[i].Message == nil:
			return missing("logEvents.member.message")
		case i > 0 && *events[i].Timestamp < *events[i-1].Timestamp:
			return errOutOfOrder
		}
	}

	if *events[len(events)-1].Timestamp-*events[0].Timestamp > maxBatchSpan.Milliseconds() {
		return errSpan
	}

	return nil
}

// PutLogEvents appends a batch of events to a stream. An event too old, too
// new or past the group's retention is not stored, and the answer reports
// where those events are in the batch, as AWS does.
func (p *Provider) PutLogEvents(
	ctx context.Context, in *logsapi.PutLogEventsInput,
) (*logsapi.PutLogEventsOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	switch {
	case in.LogGroupName == nil:
		return nil, missing("logGroupName")
	case in.LogStreamName == nil:
		return nil, missing("logStreamName")
	}

	err = checkEvents(in.LogEvents)
	if err != nil {
		return nil, err
	}

	now := p.millis()

	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	g, err := c.state.lookupGroup(*in.LogGroupName)
	if err != nil {
		return nil, err
	}

	s := g.streams[*in.LogStreamName]
	if s == nil {
		return nil, errStreamMissing
	}

	expired := int64(math.MinInt64)
	if g.retention != nil {
		expired = now - int64(*g.retention)*day
	}

	kept, bytes, rejected := admit(in.LogEvents, now, expired)

	s.mu.Lock()

	if len(kept) > 0 {
		first := g.nextSeq.Add(uint64(len(kept))) - uint64(len(kept))
		for i := range kept {
			kept[i].Seq = first + uint64(i)
		}

		s.insert(kept)
		s.storedBytes.Add(bytes)
	}

	s.uploads++
	s.lastIngestion = now
	token := sequenceToken(s.uploads)

	s.mu.Unlock()

	return &logsapi.PutLogEventsOutput{NextSequenceToken: &token, RejectedLogEventsInfo: rejected}, nil
}

// admit returns the events of a batch that a put stores, ingested at now, and
// the bytes of their messages. An event older than tooOld, newer than tooNew
// or before expired is left out, and rejected says where those are in the
// batch; it is nil when none is.
func admit(events []logsapi.InputLogEvent, now, expired int64) ([]event, int64, *logsapi.RejectedLogEventsInfo) {
	var (
		rejected logsapi.RejectedLogEventsInfo
		rejects  bool
		kept     = make([]event, 0, len(events))
		bytes    int64
	)

	for i := range events {
		// A batch holds at most 10,000 events, so its index fits an int32.
		ts, index := *events[i].Timestamp, int32(i)

		switch {
		case ts < now-tooOld.Milliseconds():
			rejected.TooOldLogEventEndIndex, rejects = new(index), true
		case ts > now+tooNew.Milliseconds():
			if rejected.TooNewLogEventStartIndex == nil {
				rejected.TooNewLogEventStartIndex = new(index)
			}

			rejects = true
		case ts < expired:
			rejected.ExpiredLogEventEndIndex, rejects = new(index), true
		default:
			kept = append(kept, event{Timestamp: ts, Ingestion: now, Message: *events[i].Message})
			bytes += int64(len(*events[i].Message))
		}
	}

	if !rejects {
		return kept, bytes, nil
	}

	return kept, bytes, &rejected
}
