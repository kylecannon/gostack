package main

import (
	"context"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	snstypes "github.com/aws/aws-sdk-go-v2/service/sns/types"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

// snsDeliveryCases cover what SNS delivers to SQS: the envelope and its
// MessageId, raw delivery, FIFO deduplication and order, and a queue in
// another region or account. Each reads the queue to the messages it expects
// and records them as a fact (received).
func snsDeliveryCases() []*Case {
	return []*Case{
		deliverEnvelopeCase(), deliverRawCase(), deliverFIFOCase(), deliverContentDedupCase(),
		deliverPlaceCase("sns/deliver/region", place{region: regionDelivery}),
		deliverPlaceCase("sns/deliver/account", place{account: otherAccount}),
	}
}

// regionDelivery is the region of the queue a topic in the harness's region
// delivers to, and otherAccount the account of the queue a topic in the
// harness's account delivers to: an access key of its 12 digits is that
// account on both servers.
const (
	regionDelivery = "us-west-2"
	otherAccount   = "111111111111"
)

// deliverPublished is how many messages the envelope and raw cases publish,
// and placePublished the region and account cases.
const (
	deliverPublished = 4
	placePublished   = 3
)

// until is a drain condition: a message with each of bodies read.
func until(bodies ...string) func([]types.Message) bool {
	return func(got []types.Message) bool {
		for _, body := range bodies {
			if !slices.ContainsFunc(got, func(m types.Message) bool { return aws.ToString(m.Body) == body }) {
				return false
			}
		}

		return true
	}
}

// byGroup orders the messages read from a FIFO queue by group, keeping the
// order read within each: SQS orders a group's messages, not the groups.
func byGroup(msgs []types.Message) []types.Message {
	out := slices.Clone(msgs)
	slices.SortStableFunc(out, func(a, b types.Message) int {
		return strings.Compare(a.Attributes[attrGroupID], b.Attributes[attrGroupID])
	})

	return out
}

// attrGroupID is the SQS system attribute of a FIFO message's group.
const attrGroupID = "MessageGroupId"

// delivered drains the queue as a positive control: a drain that never read
// what done waits for on both sides stops the run (setupFailure), since two
// queues SNS delivered the same part of, or nothing, to compare equal.
func delivered(
	ctx context.Context, s *Session, p place, url string, done func([]types.Message) bool,
) []types.Message {
	var got []types.Message

	s.setup(func() string {
		got = drain(ctx, s, p, url, done)
		if !done(got) {
			return ""
		}

		return "delivered"
	})

	return got
}

// queueCase is a case with a topic and a queue of its own (withQueue), the
// queue subscribed to the topic with subAttrs.
func queueCase(
	name string, topicAttrs map[string]string, p place, subAttrs map[string]string,
	body func(ctx context.Context, s *Session, arn, url string),
) *Case {
	return withQueue(name, topicAttrs, p, func(ctx context.Context, s *Session, arn, queue, url string) {
		subscribeSetup(ctx, s, &sns.SubscribeInput{
			TopicArn: aws.String(arn), Protocol: aws.String(protoSQS), Endpoint: aws.String(queue),
			Attributes: subAttrs,
		})
		body(ctx, s, arn, url)
	})
}

// withQueue is a topic case (topicCase) with a queue of its own in p, a FIFO
// queue for a FIFO topic, which body is given the ARN and URL of, and which
// is deleted after it.
func withQueue(
	name string, topicAttrs map[string]string, p place,
	body func(ctx context.Context, s *Session, arn, queue, url string),
) *Case {
	q := queueName(name, "")

	var queueAttrs map[string]string
	if topicAttrs[attrFifoTopic] == valTrue {
		q += ".fifo"
		queueAttrs = map[string]string{"FifoQueue": valTrue}
	}

	return topicCase(name, topicAttrs, func(ctx context.Context, s *Session, arn string) {
		url := createQueue(ctx, s, p, q, queueAttrs)
		body(ctx, s, arn, p.arn(q), url)
		deleteQueue(ctx, s, p, url)
	})
}

func withMessageAttrs(attrs map[string]snstypes.MessageAttributeValue) func(*sns.PublishInput) {
	return func(in *sns.PublishInput) { in.MessageAttributes = attrs }
}

// deliverEnvelopeCase checks the envelope a queue is sent: each message's
// MessageId must be the one its Publish or PublishBatch answered.
func deliverEnvelopeCase() *Case {
	return queueCase("sns/deliver/envelope", nil, place{}, nil,
		func(ctx context.Context, s *Session, arn, url string) {
			publish(ctx, s, message(arn, withSubject("s"), withMessageAttrs(map[string]snstypes.MessageAttributeValue{
				"s": strAttr("x"),
				"n": {DataType: aws.String("Number"), StringValue: aws.String("1.5")},
				"b": {DataType: aws.String("Binary"), BinaryValue: []byte{1, 2, 3}},
			})))
			publish(ctx, s, message(arn, withBody(`{"default":"d","sqs":"to sqs"}`), withStructure("json")))
			publishBatch(ctx, s, arn, entry("1", "a"), entry("2", "b"))
			received(s, "envelopes", delivered(ctx, s, place{}, url, count(deliverPublished)))
		})
}

// deliverRawCase checks raw delivery: the message as published, with its
// attributes as SQS message attributes.
func deliverRawCase() *Case {
	return queueCase("sns/deliver/raw", nil, place{}, map[string]string{attrRawDelivery: valTrue},
		func(ctx context.Context, s *Session, arn, url string) {
			publish(ctx, s, message(arn, withSubject("s"), withMessageAttrs(map[string]snstypes.MessageAttributeValue{
				"s": strAttr("x"),
				"n": {DataType: aws.String("Number"), StringValue: aws.String("1.5")},
				"b": {DataType: aws.String("Binary"), BinaryValue: []byte{1, 2, 3}},
				"a": {DataType: aws.String("String.Array"), StringValue: aws.String(`["a",1]`)},
			})))
			publish(ctx, s, message(arn, withBody(`{"default":"d","sqs":"to sqs"}`), withStructure("json")))
			publishBatch(ctx, s, arn, entry("1", "a"), entry("2", "b"))
			received(s, "raw", delivered(ctx, s, place{}, url, count(deliverPublished)))
		})
}

// deliverFIFOCase checks a FIFO topic's delivery to a FIFO queue: each
// group's messages in publish order, with their group and deduplication ids,
// and a message whose deduplication id repeats delivered once. The last
// message, in the group of the repeat, is read last of that group, so a
// repeat delivered at all is read before it.
func deliverFIFOCase() *Case {
	return queueCase("sns/deliver/fifo", map[string]string{attrFifoTopic: valTrue}, place{},
		map[string]string{attrRawDelivery: valTrue},
		func(ctx context.Context, s *Session, arn, url string) {
			for _, m := range [][3]string{
				{"g1", "d1", "a1"},
				{"g2", "d2", "b1"},
				{"g1", "d3", "a2"},
				{"g1", "d1", "a1 again"},
				{"g2", "d4", "b2"},
				{"g1", "d5", "a3"},
				{"g2", "d6", "g2 end"},
			} {
				publish(ctx, s, message(arn, withGroup(m[0]), withDedup(m[1]), withBody(m[2])))
			}

			publishBatch(ctx, s, arn, fifoEntry("1", "g1", "d7", "a4"), fifoEntry("2", "g1", "d3", "a2 again"),
				fifoEntry("3", "g1", "d8", "g1 end"))
			receivedInOrder(s, "fifo", byGroup(delivered(ctx, s, place{}, url, until("g1 end", "g2 end"))))
		})
}

func fifoEntry(id, group, dedup, msg string) snstypes.PublishBatchRequestEntry {
	e := entry(id, msg)
	e.MessageGroupId, e.MessageDeduplicationId = aws.String(group), aws.String(dedup)

	return e
}

// deliverContentDedupCase checks a FIFO topic with content-based
// deduplication: a message is sent to the FIFO queue with a deduplication id
// derived from its body, and a repeated body is delivered once.
func deliverContentDedupCase() *Case {
	return queueCase("sns/deliver/content-dedup",
		map[string]string{attrFifoTopic: valTrue, attrContentDedup: valTrue}, place{},
		map[string]string{attrRawDelivery: valTrue},
		func(ctx context.Context, s *Session, arn, url string) {
			for _, body := range []string{"one", "two", "one", "end"} {
				publish(ctx, s, message(arn, withGroup("g"), withBody(body)))
			}

			receivedInOrder(s, "content-dedup", delivered(ctx, s, place{}, url, until("end")))
		})
}

// deliverPlaceCase checks delivery to a queue in another region or account
// than the topic's, raw so the queue holds the messages as published.
func deliverPlaceCase(name string, p place) *Case {
	return queueCase(name, nil, p, map[string]string{attrRawDelivery: valTrue},
		func(ctx context.Context, s *Session, arn, url string) {
			publish(ctx, s, message(arn, withBody("one")))
			publishBatch(ctx, s, arn, entry("1", "two"), entry("2", "three"))
			received(s, "elsewhere", delivered(ctx, s, p, url, count(placePublished)))
		})
}
