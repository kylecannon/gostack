package lambda

import (
	"bytes"
	"context"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"strings"
	"time"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

const (
	// streamRecordsMax is the most records one GetRecords returns.
	streamRecordsMax = 1000
	// streamRetryBackoff is where the wait between two attempts at a batch
	// starts, ExponentialBackoff's default.
	streamRetryBackoff = 500 * time.Millisecond
	streamEnabled      = "ENABLED"
	// streamBatch is a stream mapping's default batch size.
	streamBatch = 100
	// unlimitedRetries is a MaximumRetryAttempts of -1.
	unlimitedRetries = -1
	decimal          = 10
)

// streamDescription is what DescribeStream answers.
type streamDescription struct {
	StreamDescription streamStatus `json:"StreamDescription"`
}

type streamStatus struct {
	StreamStatus string        `json:"StreamStatus"`
	Shards       []streamShard `json:"Shards"`
}

type streamShard struct {
	ShardID string `json:"ShardId"`
}

// streamSource is a DynamoDB stream a mapping polls, as LocalStack's
// DynamoDBPoller with its StreamPoller: one shard each poll, in turn.
type streamSource struct {
	p                 *Provider
	uuid              string
	arn               string
	region, accountID string
	position          string
	batch             int32
	window            time.Duration
	maxRetries        int32
	onFailure         string
	filters           []*compiledFilter
	target            *mappingTarget

	// shards are the iterators by shard, read again when empty; order is the
	// shards in the order they came, and next the one the next poll reads.
	shards map[string]string
	order  []string
	next   int
	// pending holds the records of a shard read and not yet handed on, while
	// a batching window gathers them, since lastFlush.
	pending   map[string][]jsontext.Value
	lastFlush map[string]time.Time
}

func newStreamSource(
	p *Provider, cfg *lambdaapi.EventSourceMappingConfiguration, filters []*compiledFilter, t *mappingTarget,
) *streamSource {
	s := &streamSource{
		p: p, uuid: str(cfg.UUID), arn: str(cfg.EventSourceArn), region: t.region, accountID: t.account,
		position: str(cfg.StartingPosition), batch: streamBatch, maxRetries: unlimitedRetries, filters: filters,
		target:  t,
		pending: map[string][]jsontext.Value{}, lastFlush: map[string]time.Time{},
	}

	if cfg.BatchSize != nil {
		s.batch = *cfg.BatchSize
	}

	if cfg.MaximumBatchingWindowInSeconds != nil {
		s.window = time.Duration(*cfg.MaximumBatchingWindowInSeconds) * time.Second
	}

	if cfg.MaximumRetryAttempts != nil {
		s.maxRetries = *cfg.MaximumRetryAttempts
	}

	if cfg.DestinationConfig != nil && cfg.DestinationConfig.OnFailure != nil {
		s.onFailure = str(cfg.DestinationConfig.OnFailure.Destination)
	}

	return s
}

// streamCall makes a DynamoDB Streams call.
func (s *streamSource) streamCall(ctx context.Context, op string, in, out any) error {
	return s.p.do(ctx, s.arn, streamsService, streamsTarget+op, in, out, nil)
}

// initShards reads the stream's shards and an iterator for each at the
// mapping's starting position. A stream that is not enabled has none.
func (s *streamSource) initShards(ctx context.Context) error {
	var desc streamDescription

	s.shards, s.order, s.next = nil, nil, 0

	err := s.streamCall(ctx, "DescribeStream", map[string]any{fieldStreamARN: s.arn}, &desc)
	if err != nil {
		return err
	}

	if desc.StreamDescription.StreamStatus != streamEnabled {
		return nil
	}

	shards := map[string]string{}

	var order []string

	for _, shard := range desc.StreamDescription.Shards {
		var it struct {
			ShardIterator string `json:"ShardIterator"`
		}

		err = s.streamCall(ctx, "GetShardIterator", map[string]any{
			fieldStreamARN: s.arn, "ShardId": shard.ShardID, "ShardIteratorType": s.position,
		}, &it)
		if err != nil {
			return err
		}

		if _, seen := shards[shard.ShardID]; !seen {
			order = append(order, shard.ShardID)
		}

		shards[shard.ShardID] = it.ShardIterator
	}

	s.shards, s.order = shards, order

	for id := range s.pending {
		if _, kept := shards[id]; !kept {
			delete(s.pending, id)
			delete(s.lastFlush, id)
		}
	}

	return nil
}

// poll reads the next shard and hands what it read to the function, as
// StreamPoller.poll_events does.
func (s *streamSource) poll(ctx context.Context) error {
	if len(s.shards) == 0 {
		err := s.initShards(ctx)
		if err != nil {
			return err
		}
	}

	if len(s.order) == 0 {
		return errEmptyPoll
	}

	if s.next >= len(s.order) {
		s.next = 0
	}

	shard := s.order[s.next]
	s.next++

	return s.pollShard(ctx, shard)
}

// pollShard reads one shard, gathers its records while the batching window
// is open, then hands them to the function in batches.
func (s *streamSource) pollShard(ctx context.Context, shard string) error {
	var out struct {
		Records           []jsontext.Value `json:"Records"`
		NextShardIterator *string          `json:"NextShardIterator"`
	}

	err := s.streamCall(ctx, "GetRecords", map[string]any{
		"ShardIterator": s.shards[shard], "Limit": min(s.batch, streamRecordsMax),
	}, &out)
	if err != nil {
		return s.recordsError(err)
	}

	if out.NextShardIterator == nil || *out.NextShardIterator == "" {
		err = s.initShards(ctx)
		if err != nil {
			return err
		}
	} else {
		s.shards[shard] = *out.NextShardIterator
	}

	if _, started := s.lastFlush[shard]; !started {
		s.lastFlush[shard] = time.Now()
	}

	s.pending[shard] = append(s.pending[shard], out.Records...)

	if len(s.pending[shard]) < int(s.batch) && time.Since(s.lastFlush[shard]) < s.window {
		return nil
	}

	collected := s.pending[shard]
	s.pending[shard], s.lastFlush[shard] = nil, time.Now()

	for chunk := range slices.Chunk(collected, int(max(s.batch, 1))) {
		s.forward(ctx, shard, chunk)

		if ctx.Err() != nil {
			return nil
		}
	}

	return nil
}

// recordsError is what a failed GetRecords leaves, as StreamPoller.get_records
// reads it: an iterator that expired or a shard that is gone reads the shards
// again, a stream that is gone backs off, and anything else is retried.
func (s *streamSource) recordsError(err error) error {
	ce, ok := errors.AsType[*callError](err)
	if !ok {
		return err
	}

	switch {
	case ce.code == "ExpiredIteratorException", ce.code == "TrimmedDataAccessException",
		strings.Contains(ce.message, "Invalid ShardId in ShardIterator"):
		s.shards = nil

		return nil
	case ce.code == "ResourceNotFoundException", ce.code == "AccessDeniedException":
		return err
	default:
		return nil
	}
}

// streamEvent is one record of the event a DynamoDB mapping invokes with.
type streamEvent struct {
	EventID        string         `json:"eventID"`
	EventName      string         `json:"eventName"`
	DynamoDB       jsontext.Value `json:"dynamodb"`
	EventSourceARN string         `json:"eventSourceARN"`
	EventSource    string         `json:"eventSource"`
	AWSRegion      string         `json:"awsRegion"`
	EventVersion   string         `json:"eventVersion"`
}

// streamRecord is what a record of GetRecords is read for.
type streamRecord struct {
	EventID   string         `json:"eventID"`
	EventName string         `json:"eventName"`
	DynamoDB  jsontext.Value `json:"dynamodb"`
}

// sequenceOf is the SequenceNumber of an event.
func sequenceOf(ev streamEvent) string {
	var d struct {
		SequenceNumber string `json:"SequenceNumber"`
	}

	_ = json.Unmarshal(ev.DynamoDB, &d)

	return d.SequenceNumber
}

// events are the records the mapping's filters match, as the function gets
// them.
func (s *streamSource) events(records []jsontext.Value) []streamEvent {
	events := make([]streamEvent, 0, len(records))

	for _, raw := range records {
		var r streamRecord
		if json.Unmarshal(raw, &r, jsontext.AllowDuplicateNames(true)) != nil {
			continue
		}

		ev := streamEvent{EventID: r.EventID, EventName: r.EventName, DynamoDB: floatCreationTime(r.DynamoDB)}

		doc := map[string]any{"eventID": r.EventID, "eventName": r.EventName, "dynamodb": decodeAny(ev.DynamoDB)}
		if !matchesAny(s.filters, doc) {
			continue
		}

		ev.EventSourceARN, ev.EventSource, ev.AWSRegion, ev.EventVersion = s.arn, "aws:dynamodb", s.region, "1.1"
		events = append(events, ev)
	}

	return events
}

// forward filters a batch and hands it to the function until it succeeds or
// its retries run out, then sends it to the on-failure destination, as
// StreamPoller.forward_events_to_target does.
func (s *streamSource) forward(ctx context.Context, shard string, records []jsontext.Value) {
	events := s.events(records)
	if len(events) == 0 {
		return
	}

	sequences := map[string]bool{}
	for _, ev := range events {
		sequences[sequenceOf(ev)] = true
	}

	var (
		attempts int32
		last     *failure
		retry    = backoff{initial: streamRetryBackoff, max: errorBackoffMax}
	)

	for len(events) > 0 && ctx.Err() == nil {
		if s.maxRetries != unlimitedRetries && attempts > s.maxRetries {
			s.failed(ctx, shard, events, last, attempts)

			return
		}

		if attempts > 0 && !sleep(ctx, s.p.pollers.paced(retry.next())) {
			return
		}

		attempts++

		payload, err := json.Marshal(map[string]any{"Records": events})
		if err != nil {
			slog.Error("Lambda DynamoDB stream batch could not be encoded", "stream", s.arn, "error", err)

			return
		}

		// A batch handed to the function is finished even when the mapping is
		// disabled meanwhile, as LocalStack's StreamPoller lets the
		// invocation it started end and only stops retrying. Only shutdown
		// stops it.
		err = s.target.send(s.p.pollers.ctx, payload) //nolint:contextcheck // the batch outlives the mapping's poller

		switch e := err.(type) { //nolint:errorlint // the target's own types
		case nil:
			return
		case *partialError:
			last = &e.failure

			failed, ok := batchItemFailures(e.answer, sequences)
			if !ok || len(failed) == 0 {
				continue
			}

			lowest := slices.MinFunc(failed, compareSequences)

			if i := slices.IndexFunc(events, func(ev streamEvent) bool { return sequenceOf(ev) == lowest }); i >= 0 {
				events = events[i:]
			}
		case *batchError:
			last = &e.failure
		default:
			slog.Error("Lambda DynamoDB stream batch failed", "stream", s.arn, "attempt", attempts, "error", err)
		}
	}
}

// compareSequences orders two sequence numbers by their value, as Python's
// min with key=int does.
func compareSequences(a, b string) int {
	x, okA := new(big.Int).SetString(a, decimal)
	y, okB := new(big.Int).SetString(b, decimal)

	if !okA || !okB {
		return strings.Compare(a, b)
	}

	return x.Cmp(y)
}

// sleep waits d, or until ctx ends, when it returns false.
func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// streamFailure is the record an on-failure destination gets of a batch
// whose retries ran out, as StreamPoller.create_dlq_event writes it.
type streamFailure struct {
	RequestContext  *failureRequest  `json:"requestContext,omitzero"`
	ResponseContext *failureResponse `json:"responseContext,omitzero"`
	BatchInfo       streamBatchInfo  `json:"DDBStreamBatchInfo"`
	Timestamp       string           `json:"timestamp"`
	Version         string           `json:"version"`
	Payload         *streamPayload   `json:"payload,omitzero"`
}

type failureRequest struct {
	RequestID              string `json:"requestId"`
	FunctionARN            string `json:"functionArn"`
	Condition              string `json:"condition"`
	ApproximateInvokeCount int32  `json:"approximateInvokeCount"`
}

type failureResponse struct {
	StatusCode      int     `json:"statusCode"`
	ExecutedVersion string  `json:"executedVersion"`
	FunctionError   *string `json:"functionError"`
}

type streamBatchInfo struct {
	FirstArrival        string `json:"approximateArrivalOfFirstRecord"`
	LastArrival         string `json:"approximateArrivalOfLastRecord"`
	BatchSize           int    `json:"batchSize"`
	EndSequenceNumber   string `json:"endSequenceNumber"`
	ShardID             string `json:"shardId"`
	StartSequenceNumber string `json:"startSequenceNumber"`
	StreamARN           string `json:"streamArn"`
}

type streamPayload struct {
	Records []streamEvent `json:"Records"`
}

// failed sends a batch whose retries ran out to the mapping's on-failure
// destination, if it has one.
func (s *streamSource) failed(ctx context.Context, shard string, events []streamEvent, last *failure, attempts int32) {
	if s.onFailure == "" {
		return
	}

	// LocalStack takes a DynamoDB record's arrival as the time it fails.
	now := time.Now().UTC()
	arrival := now.Format("2006-01-02T15:04:05") + "Z"

	record := streamFailure{
		BatchInfo: streamBatchInfo{
			FirstArrival: arrival, LastArrival: arrival, BatchSize: len(events),
			EndSequenceNumber: sequenceOf(events[len(events)-1]), ShardID: shard,
			StartSequenceNumber: sequenceOf(events[0]), StreamARN: s.arn,
		},
		Timestamp: now.Format(millisTimestamp), Version: "1.0",
	}

	if last != nil {
		record.RequestContext = &failureRequest{
			RequestID: last.requestID, FunctionARN: s.target.functionARN, Condition: "RetryAttemptsExhausted",
			ApproximateInvokeCount: attempts,
		}

		record.ResponseContext = &failureResponse{StatusCode: last.status, ExecutedVersion: last.executedVersion}
		if last.functionError != "" {
			record.ResponseContext.FunctionError = new(last.functionError)
		}
	}

	err := s.sendFailure(ctx, shard, now, record, events)
	if err != nil {
		slog.Error("Lambda DynamoDB stream failure record not sent", "destination", s.onFailure, "error", err)
	}
}

// sendFailure writes the failure record to the on-failure destination.
func (s *streamSource) sendFailure(
	ctx context.Context, shard string, now time.Time, record streamFailure, events []streamEvent,
) error {
	switch arnPart(s.onFailure, arnServicePart) {
	case destinationSQS, destinationSNS:
		body, err := pyJSON(record)
		if err != nil {
			return err
		}

		if arnPart(s.onFailure, arnServicePart) == destinationSQS {
			return s.p.sendToQueue(ctx, s.onFailure, body, nil)
		}

		return s.p.publishToTopic(ctx, s.onFailure, body, nil)
	case destinationS3:
		record.Payload = &streamPayload{Records: events}

		body, err := pyJSON(record)
		if err != nil {
			return err
		}

		key := "aws/lambda/" + s.uuid + "/" + shard + "/" + now.Format("2006/01/02") + "/" +
			now.Format("2006-01-02T15.04.05") + "-" + randomUUID()

		return s.p.putObject(ctx, s.accountID, s.region, s.onFailure, key, []byte(body))
	default:
		slog.Warn("Lambda on-failure destination service is not supported", "destination", s.onFailure)

		return nil
	}
}

// pyJSON writes v as Python's json.dumps does.
func pyJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("encode a failure record: %w", err)
	}

	out, err := pyDumps(raw)
	if err != nil {
		return "", err
	}

	return string(out), nil
}

// floatCreationTime writes a record's ApproximateCreationDateTime as the
// float of its epoch seconds, as DynamoDBPoller.transform_into_events does.
func floatCreationTime(raw jsontext.Value) jsontext.Value {
	names, err := objectNames(raw)
	if err != nil {
		return raw
	}

	var fields map[string]jsontext.Value
	if json.Unmarshal(raw, &fields) != nil {
		return raw
	}

	created, ok := fields["ApproximateCreationDateTime"]
	if !ok {
		return raw
	}

	var seconds jsonv1.Number
	if jsonv1.Unmarshal(created, &seconds) != nil {
		return raw
	}

	literal := seconds.String()
	if !strings.ContainsAny(literal, ".eE") {
		literal += ".0"
	}

	fields["ApproximateCreationDateTime"] = jsontext.Value(appendPyNumber(nil, literal))

	var out bytes.Buffer

	out.WriteByte('{')

	for i, name := range names {
		if i > 0 {
			out.WriteByte(',')
		}

		key, _ := jsontext.AppendQuote(nil, name)
		out.Write(key)
		out.WriteByte(':')
		out.Write(fields[name])
	}

	out.WriteByte('}')

	return jsontext.Value(out.Bytes())
}
