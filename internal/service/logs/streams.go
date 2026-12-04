package logs

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	logsapi "github.com/kylecannon/gostack/internal/api/logs"
)

const (
	orderByName      = "LogStreamName"
	orderByLastEvent = "LastEventTime"
)

var errStreamExists = logsapi.NewResourceAlreadyExistsException("The specified log stream already exists")

// checkStreamName is the check AWS makes of a new stream's name.
func checkStreamName(name *string) error {
	switch {
	case name == nil:
		return missing("logStreamName")
	case *name == "":
		return tooShort("logStreamName")
	case utf8.RuneCountInString(*name) > maxNameLength:
		return errNameTooLong
	case !streamNameRE.MatchString(*name):
		return invalid("logStreamName", *name, "Member must satisfy regular expression pattern: "+streamNamePattern)
	}

	return nil
}

// CreateLogStream creates an empty stream in a group.
func (p *Provider) CreateLogStream(
	ctx context.Context, in *logsapi.CreateLogStreamInput,
) (*logsapi.CreateLogStreamOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	if in.LogGroupName == nil {
		return nil, missing("logGroupName")
	}

	err = in.Validate()
	if err != nil {
		return nil, err
	}

	err = checkStreamName(in.LogStreamName)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	g, err := c.state.lookupGroup(*in.LogGroupName)
	if err != nil {
		return nil, err
	}

	if g.streams[*in.LogStreamName] != nil {
		return nil, errStreamExists
	}

	g.streams[*in.LogStreamName] = &stream{name: *in.LogStreamName, created: p.millis()}

	return &logsapi.CreateLogStreamOutput{}, nil
}

// DeleteLogStream removes a stream with its events.
func (p *Provider) DeleteLogStream(
	ctx context.Context, in *logsapi.DeleteLogStreamInput,
) (*logsapi.DeleteLogStreamOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = in.Validate()
	if err != nil {
		return nil, err
	}

	switch {
	case in.LogGroupName == nil:
		return nil, missing("logGroupName")
	case in.LogStreamName == nil:
		return nil, missing("logStreamName")
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	g, err := c.state.lookupGroup(*in.LogGroupName)
	if err != nil {
		return nil, err
	}

	if g.streams[*in.LogStreamName] == nil {
		return nil, errStreamMissing
	}

	delete(g.streams, *in.LogStreamName)

	return &logsapi.DeleteLogStreamOutput{}, nil
}

// streamRow is a stream as DescribeLogStreams writes it, with what it sorts
// by.
type streamRow struct {
	out       logsapi.LogStream
	lastEvent int64
}

// describeStream is a stream as DescribeLogStreams writes it: the event
// fields only once it has events, as moto writes it.
func (c *call) describeStream(groupName string, s *stream) streamRow {
	s.mu.RLock()
	defer s.mu.RUnlock()

	row := streamRow{out: logsapi.LogStream{
		LogStreamName: new(s.name),
		CreationTime:  new(s.created),
		Arn:           new(streamARN(c.account, c.region, groupName, s.name)),
		StoredBytes:   new(s.storedBytes.Load()),
	}}

	if len(s.events) > 0 {
		row.lastEvent = s.events[len(s.events)-1].Timestamp
		row.out.FirstEventTimestamp = new(s.events[0].Timestamp)
		row.out.LastEventTimestamp = new(row.lastEvent)
		row.out.LastIngestionTime = new(s.lastIngestion)
		row.out.UploadSequenceToken = new(strconv.FormatInt(s.uploads, 10))
	}

	return row
}

// DescribeLogStreams lists a group's streams by name or by their newest
// event, filtered by a name prefix. Its token is moto's: the group and the last
// stream returned, "<group>@<stream>".
func (p *Provider) DescribeLogStreams(
	ctx context.Context, in *logsapi.DescribeLogStreamsInput,
) (*logsapi.DescribeLogStreamsOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name, err := groupName(in.LogGroupName, in.LogGroupIdentifier, logsapi.NewValidationException(nameAndARN))
	if err != nil {
		return nil, err
	}

	err = in.Validate()
	if err != nil {
		return nil, err
	}

	orderBy, prefix := orderByName, deref(in.LogStreamNamePrefix)
	if in.OrderBy != nil {
		orderBy = *in.OrderBy
	}

	switch {
	case orderBy != orderByName && orderBy != orderByLastEvent:
		return nil, invalid("orderBy", orderBy, "Member must satisfy enum value set: [LogStreamName, LastEventTime]")
	case orderBy == orderByLastEvent && prefix != "":
		return nil, logsapi.NewInvalidParameterException("Cannot order by LastEventTime with a logStreamNamePrefix.")
	}

	limit := describeLimit
	if in.Limit != nil {
		limit = int(*in.Limit)
	}

	rows, err := c.streamRows(name, prefix)
	if err != nil {
		return nil, err
	}

	if orderBy == orderByLastEvent {
		slices.SortStableFunc(rows, func(a, b streamRow) int { return cmp.Compare(a.lastEvent, b.lastEvent) })
	}

	if isTrue(in.Descending) {
		slices.Reverse(rows)
	}

	rows = resume(rows, name, in.NextToken)

	rows, next := page(rows, limit, func(r streamRow) string { return name + "@" + *r.out.LogStreamName })

	out := &logsapi.DescribeLogStreamsOutput{LogStreams: make([]logsapi.LogStream, 0, len(rows)), NextToken: next}
	for i := range rows {
		out.LogStreams = append(out.LogStreams, rows[i].out)
	}

	return out, nil
}

// streamRows describes the streams of a group whose name has prefix, sorted by
// name.
func (c *call) streamRows(groupName, prefix string) ([]streamRow, error) {
	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	g, err := c.state.lookupGroup(groupName)
	if err != nil {
		return nil, err
	}

	rows := make([]streamRow, 0, len(g.streams))

	for _, streamName := range slices.Sorted(maps.Keys(g.streams)) {
		if strings.HasPrefix(streamName, prefix) {
			rows = append(rows, c.describeStream(groupName, g.streams[streamName]))
		}
	}

	return rows, nil
}

// resume returns the rows after the stream the token names. A token of another
// group, or of a stream no longer listed, resumes nowhere: moto answers it with
// no streams.
func resume(rows []streamRow, groupName string, token *string) []streamRow {
	if token == nil {
		return rows
	}

	tokenGroup, streamName, found := strings.Cut(*token, "@")
	if !found || tokenGroup != groupName {
		return nil
	}

	at := slices.IndexFunc(rows, func(r streamRow) bool { return *r.out.LogStreamName == streamName })
	if at < 0 {
		return nil
	}

	return rows[at+1:]
}

// lookupStream returns the stream of a group. The caller holds the State's
// lock.
func (s *State) lookupStream(groupName, streamName string) (*stream, error) {
	g, err := s.lookupGroup(groupName)
	if err != nil {
		return nil, err
	}

	st := g.streams[streamName]
	if st == nil {
		return nil, errStreamMissing
	}

	return st, nil
}

// sequenceToken is the token PutLogEvents answers after the n-th upload, as
// moto writes it.
func sequenceToken(n int64) string {
	return fmt.Sprintf("%056d", n)
}
