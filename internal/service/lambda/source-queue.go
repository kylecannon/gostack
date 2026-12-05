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
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// The most messages one ReceiveMessage takes and the longest it waits,
// beyond which LocalStack's SqsPoller asks SQS for more with its override
// headers.
const (
	sqsReceiveMax = 10
	sqsWaitMax    = 20
	// sqsMiniBatch is how many messages LocalStack hands the function at most
	// in one invocation.
	sqsMiniBatch = 2500
)

// queueSource is an SQS queue a mapping polls, as LocalStack's SqsPoller.
type queueSource struct {
	p       *Provider
	arn     string
	url     string
	region  string
	fifo    bool
	batch   int32
	window  int32
	filters []*compiledFilter
	target  *mappingTarget
}

func newQueueSource(
	p *Provider, cfg *lambdaapi.EventSourceMappingConfiguration, filters []*compiledFilter, t *mappingTarget,
) *queueSource {
	arn := str(cfg.EventSourceArn)

	q := &queueSource{
		p: p, arn: arn, url: queueURL(arn), region: arnPart(arn, 3), //nolint:mnd // ARN parts
		fifo: strings.HasSuffix(arn, ".fifo"), batch: sqsReceiveMax, filters: filters, target: t,
	}

	if cfg.BatchSize != nil {
		q.batch = *cfg.BatchSize
	}

	if cfg.MaximumBatchingWindowInSeconds != nil {
		q.window = *cfg.MaximumBatchingWindowInSeconds
	}

	return q
}

// sqsMessage is a message ReceiveMessage answers.
type sqsMessage struct {
	MessageID              string         `json:"MessageId"`
	ReceiptHandle          string         `json:"ReceiptHandle"`
	MD5OfBody              string         `json:"MD5OfBody"`
	Body                   *string        `json:"Body"`
	Attributes             jsontext.Value `json:"Attributes"`
	MD5OfMessageAttributes string         `json:"MD5OfMessageAttributes"`
	MessageAttributes      jsontext.Value `json:"MessageAttributes"`
}

// sqsEvent is one record of the event an SQS mapping invokes with.
type sqsEvent struct {
	MessageID              string         `json:"messageId"`
	ReceiptHandle          string         `json:"receiptHandle"`
	Body                   string         `json:"body"`
	Attributes             jsontext.Value `json:"attributes"`
	MessageAttributes      jsontext.Value `json:"messageAttributes"`
	MD5OfBody              string         `json:"md5OfBody"`
	MD5OfMessageAttributes string         `json:"md5OfMessageAttributes,omitzero"`
	EventSourceARN         string         `json:"eventSourceARN"`
	EventSource            string         `json:"eventSource"`
	AWSRegion              string         `json:"awsRegion"`
}

// countOverride is the header that lets one call receive or delete more than
// ten messages, sent only when needed.
func (q *queueSource) countOverride() http.Header {
	h := http.Header{}

	if q.batch > sqsReceiveMax {
		h.Set(sqsMessageHeader, itoa(q.batch))
	}

	return h
}

// receiveOverrides is countOverride with the header that lets a receive
// wait longer than 20 s.
func (q *queueSource) receiveOverrides() http.Header {
	h := q.countOverride()

	if q.window > sqsWaitMax {
		h.Set(sqsWaitHeader, itoa(q.window))
	}

	return h
}

// poll receives a batch and hands it to the function, as
// SqsPoller.poll_events does: a batch that fails stays in the queue, to come
// back once it is visible again.
func (q *queueSource) poll(ctx context.Context) error {
	var out struct {
		Messages []sqsMessage `json:"Messages"`
	}

	err := q.p.do(ctx, q.arn, sqsService, sqsTargetPrefix+"ReceiveMessage", map[string]any{
		fieldQueueURL:                 q.url,
		"MaxNumberOfMessages":         min(q.batch, sqsReceiveMax),
		"WaitTimeSeconds":             min(q.window, sqsWaitMax),
		"MessageAttributeNames":       []string{"All"},
		"MessageSystemAttributeNames": []string{"All"},
	}, &out, q.receiveOverrides())
	if err != nil {
		return err
	}

	if len(out.Messages) == 0 {
		return errEmptyPoll
	}

	// A batch taken from the queue is finished, and what the function
	// processed deleted, even when the mapping is disabled meanwhile, as
	// LocalStack's poller finishes the batch it received. Only shutdown
	// stops it.
	work := q.p.pollers.ctx

	for start := 0; start < len(out.Messages); start += sqsMiniBatch {
		batch := out.Messages[start:min(start+sqsMiniBatch, len(out.Messages))]

		groups := [][]sqsMessage{batch}
		if q.fifo {
			groups = byMessageGroup(batch)
		}

		for _, group := range groups {
			err = q.handle(work, group) //nolint:contextcheck // the batch outlives the mapping's poller
			if work.Err() != nil {
				return nil //nolint:nilerr // shutting down
			}

			if err != nil {
				slog.Warn("Lambda SQS batch processing failed", "queue", q.arn, "error", err)
			}
		}
	}

	return nil
}

// byMessageGroup splits a FIFO queue's messages by MessageGroupId, in the
// order each group first appears.
func byMessageGroup(messages []sqsMessage) [][]sqsMessage {
	var (
		order  []string
		groups = map[string][]sqsMessage{}
	)

	for _, m := range messages {
		var attrs struct {
			MessageGroupID string `json:"MessageGroupId"`
		}

		_ = json.Unmarshal(m.Attributes, &attrs)

		if _, seen := groups[attrs.MessageGroupID]; !seen {
			order = append(order, attrs.MessageGroupID)
		}

		groups[attrs.MessageGroupID] = append(groups[attrs.MessageGroupID], m)
	}

	out := make([][]sqsMessage, 0, len(order))
	for _, id := range order {
		out = append(out, groups[id])
	}

	return out
}

// handle filters the messages, deletes the ones no filter matches, hands the
// rest to the function and deletes the ones it processed, as
// SqsPoller.handle_messages does.
func (q *queueSource) handle(ctx context.Context, messages []sqsMessage) error {
	events := make([]sqsEvent, 0, len(messages))
	matched := map[string]bool{}
	discarded := map[string]bool{}

	for _, m := range messages {
		ev, doc := sqsEventOf(m)
		if !matchesAny(q.filters, doc) {
			discarded[m.MessageID] = true

			continue
		}

		ev.EventSourceARN, ev.EventSource, ev.AWSRegion = q.arn, "aws:sqs", q.region
		events = append(events, ev)
		matched[m.MessageID] = true
	}

	for id := range matched {
		delete(discarded, id)
	}

	err := q.remove(ctx, messages, discarded)
	if err != nil {
		return err
	}

	if len(events) == 0 {
		return nil
	}

	payload, err := json.Marshal(map[string]any{"Records": events})
	if err != nil {
		return fmt.Errorf("encode the SQS event: %w", err)
	}

	err = q.target.send(ctx, payload)

	processed := matched

	if pe, ok := errors.AsType[*partialError](err); ok {
		failed, valid := batchItemFailures(pe.answer, matched)
		if !valid {
			return err
		}

		processed = map[string]bool{}

		for id := range matched {
			processed[id] = true
		}

		for _, id := range failed {
			delete(processed, id)
		}
	} else if err != nil {
		return err
	}

	return q.remove(ctx, messages, processed)
}

// remove deletes the messages whose ids are in ids, numbering the entries by
// their place among messages.
func (q *queueSource) remove(ctx context.Context, messages []sqsMessage, ids map[string]bool) error {
	if len(ids) == 0 {
		return nil
	}

	entries := make([]map[string]string, 0, len(ids))

	for i, m := range messages {
		if ids[m.MessageID] {
			entries = append(entries, map[string]string{"Id": strconv.Itoa(i), "ReceiptHandle": m.ReceiptHandle})
		}
	}

	return q.p.do(ctx, q.arn, sqsService, sqsTargetPrefix+"DeleteMessageBatch",
		map[string]any{fieldQueueURL: q.url, "Entries": entries}, nil, q.countOverride())
}

// sqsEventOf is the record of a message and the document filters match it
// on, whose body is the message's body decoded when it is JSON. The record's
// body is then that JSON written again as Python writes it, or the string a
// JSON string decodes to.
func sqsEventOf(m sqsMessage) (sqsEvent, map[string]any) {
	body := "MessageBody"
	if m.Body != nil {
		body = *m.Body
	}

	attrs := m.Attributes
	if len(attrs) == 0 || string(attrs) == jsonNull {
		attrs = jsontext.Value("{}")
	}

	msgAttrs := lowerAttributeKeys(m.MessageAttributes)

	ev := sqsEvent{
		MessageID: m.MessageID, ReceiptHandle: m.ReceiptHandle, Body: body, Attributes: attrs,
		MessageAttributes: msgAttrs, MD5OfBody: m.MD5OfBody, MD5OfMessageAttributes: m.MD5OfMessageAttributes,
	}

	var parsed any = body

	var decoded any
	if jsonv1.Unmarshal([]byte(body), &decoded) == nil {
		parsed = decoded
		ev.Body = pyBody(body, decoded)
	}

	doc := map[string]any{
		"messageId": m.MessageID, "receiptHandle": m.ReceiptHandle, "body": parsed,
		"attributes": decodeAny(attrs), "messageAttributes": decodeAny(msgAttrs), "md5OfBody": m.MD5OfBody,
	}

	if m.MD5OfMessageAttributes != "" {
		doc["md5OfMessageAttributes"] = m.MD5OfMessageAttributes
	}

	return ev, doc
}

// pyBody is a JSON body as SqsPoller hands it on: the string a JSON string
// decodes to, anything else written again by Python's json.dumps.
func pyBody(body string, decoded any) string {
	if s, isString := decoded.(string); isString {
		return s
	}

	dumped, err := pyDumps([]byte(body))
	if err != nil {
		return body
	}

	return string(dumped)
}

// decodeAny decodes raw JSON as eventpattern matches it.
func decodeAny(raw []byte) any {
	var v any

	_ = jsonv1.Unmarshal(raw, &v)

	return v
}

// lowerAttributeKeys writes message attributes with the first letter of each
// attribute's keys in lower case, stringValue and dataType, as LocalStack's
// message_attributes_to_lower does. None is {}.
func lowerAttributeKeys(raw jsontext.Value) jsontext.Value {
	if len(raw) == 0 || string(raw) == jsonNull {
		return jsontext.Value("{}")
	}

	var attrs map[string]jsontext.Value

	names, err := objectNames(raw)
	if err != nil || json.Unmarshal(raw, &attrs) != nil {
		return raw
	}

	var out bytes.Buffer

	out.WriteByte('{')

	for i, name := range names {
		if i > 0 {
			out.WriteByte(',')
		}

		key, _ := jsontext.AppendQuote(nil, name)
		out.Write(key)
		out.WriteByte(':')
		out.Write(lowerObjectKeys(attrs[name]))
	}

	out.WriteByte('}')

	return jsontext.Value(out.Bytes())
}

// lowerObjectKeys writes an object with the first letter of each key in
// lower case, in the order they came. Anything else is left as it is.
func lowerObjectKeys(raw jsontext.Value) []byte {
	var fields map[string]jsontext.Value

	names, err := objectNames(raw)
	if err != nil || json.Unmarshal(raw, &fields) != nil {
		return raw
	}

	var out bytes.Buffer

	out.WriteByte('{')

	for i, name := range names {
		if i > 0 {
			out.WriteByte(',')
		}

		key, _ := jsontext.AppendQuote(nil, lowerFirst(name))
		out.Write(key)
		out.WriteByte(':')
		out.Write(fields[name])
	}

	out.WriteByte('}')

	return out.Bytes()
}

// objectNames is the member names of a JSON object in the order they come.
func objectNames(raw jsontext.Value) ([]string, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(raw))

	tok, err := dec.ReadToken()
	if err != nil {
		return nil, fmt.Errorf("read an object: %w", err)
	}

	if tok.Kind() != '{' {
		return nil, errors.New("not an object")
	}

	var names []string

	for dec.PeekKind() != '}' {
		name, err := dec.ReadToken()
		if err != nil {
			return nil, fmt.Errorf("read a name: %w", err)
		}

		names = append(names, name.String())

		err = dec.SkipValue()
		if err != nil {
			return nil, fmt.Errorf("read a value: %w", err)
		}
	}

	return names, nil
}

// lowerFirst is s with its first letter in lower case.
func lowerFirst(s string) string {
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError {
		return s
	}

	return string(unicode.ToLower(r)) + s[size:]
}
