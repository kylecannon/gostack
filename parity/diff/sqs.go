package main

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/sqs/types"
	"github.com/aws/smithy-go"
)

// serviceSQS is SQS's service name. SQS has no corpus of its own: the SNS
// cases read what SNS delivered with SQS calls, which the SQS rules
// normalize.
const serviceSQS = "sqs"

// Operation names the SQS rules and the delivery cases share.
const (
	opReceiveMessage = "ReceiveMessage"
	opCreateQueue    = "CreateQueue"
)

// deliveryTimeout bounds how long a case waits for what SNS delivered to a
// queue. Both servers deliver in well under a second; a side that delivers
// nothing waits it out once per read.
const deliveryTimeout = 10 * time.Second

// receiveMax is the most messages one ReceiveMessage answers.
const receiveMax = 10

var _ = register(&harnessService{
	name:    serviceSQS,
	rules:   sqsRules,
	warm:    warmSQS,
	client:  func(cfg aws.Config) any { return sqs.NewFromConfig(cfg) },
	options: reflect.TypeFor[sqs.Options](),
})

// warmSQS is SQS's warm-up call, ListQueues.
func warmSQS(ctx context.Context, sd *side) error {
	_, err := sd.sqs().ListQueues(ctx, &sqs.ListQueuesInput{})

	return err //nolint:wrapcheck // warmUntil names the service and side
}

// sqs is the side's SQS client.
func (sd *side) sqs() *sqs.Client {
	c, _ := sd.clients[serviceSQS].(*sqs.Client)

	return c
}

// sqsFn is the shape of an SQS client method.
type sqsFn[I, O any] = func(context.Context, *I, ...func(*sqs.Options)) (*O, error)

// place is an account and region a queue lives in; the zero place is the
// harness's own account and region.
type place struct {
	account string
	region  string
}

// at sends fn's calls to p: its region, and its account through an access key
// of the account's 12 digits, which both servers read as that account.
func at[I, O any](p place, fn sqsFn[I, O]) sqsFn[I, O] {
	return func(ctx context.Context, in *I, opts ...func(*sqs.Options)) (*O, error) {
		return fn(ctx, in, append(opts, func(o *sqs.Options) {
			if p.region != "" {
				o.Region = p.region
			}

			if p.account != "" && p.account != account {
				o.Credentials = credentials.NewStaticCredentialsProvider(p.account, "test", "")
			}
		})...)
	}
}

// arn is the ARN of the queue name in p.
func (p place) arn(name string) string {
	return "arn:aws:sqs:" + cmp.Or(p.region, region) + ":" + cmp.Or(p.account, account) + ":" + name
}

// queueName derives a queue name from a case name and a suffix, so each
// concurrent case has its own queues and both sides use the same names.
func queueName(caseName, suffix string) string {
	return "q" + strings.TrimPrefix(snsName(caseName), "t") + suffix
}

// createQueue creates the queue name in p as a setup call, with attrs, and
// answers its URL, "" when it answered none.
func createQueue(ctx context.Context, s *Session, p place, name string, attrs map[string]string) string {
	return s.setup(func() string {
		out, _ := call(ctx, s, opCreateQueue, &sqs.CreateQueueInput{QueueName: aws.String(name), Attributes: attrs},
			at(p, s.side.sqs().CreateQueue))
		if out == nil {
			return ""
		}

		return aws.ToString(out.QueueUrl)
	})
}

// deleteQueue deletes the queue at url in p.
func deleteQueue(ctx context.Context, s *Session, p place, url string) {
	_, _ = call(ctx, s, "DeleteQueue", &sqs.DeleteQueueInput{QueueUrl: aws.String(url)}, at(p, s.side.sqs().DeleteQueue))
}

// drain reads the queue at url in p until done holds for what it has read,
// or deliveryTimeout passes, deleting each message it reads, and answers the
// messages in the order read. Its calls are not recorded: how many messages
// one ReceiveMessage answers depends on timing, so a case records what drain
// answered as a fact. A read that gets no answer sets the session's fatal
// error, as a recorded call's would.
func drain(ctx context.Context, s *Session, p place, url string, done func([]types.Message) bool) []types.Message {
	var got []types.Message

	deadline := time.Now().Add(deliveryTimeout)
	receive := at(p, s.side.sqs().ReceiveMessage)
	remove := at(p, s.side.sqs().DeleteMessage)

	for url != "" && !done(got) && time.Now().Before(deadline) && ctx.Err() == nil {
		out, err := receive(ctx, &sqs.ReceiveMessageInput{
			QueueUrl: aws.String(url), MaxNumberOfMessages: receiveMax, WaitTimeSeconds: 1,
			MessageSystemAttributeNames: []types.MessageSystemAttributeName{types.MessageSystemAttributeNameAll},
			MessageAttributeNames:       []string{"All"},
		})
		if !s.answered(opReceiveMessage, err) || out == nil {
			return got
		}

		for _, m := range out.Messages {
			_, err = remove(ctx, &sqs.DeleteMessageInput{QueueUrl: aws.String(url), ReceiptHandle: m.ReceiptHandle})
			if !s.answered("DeleteMessage", err) {
				return got
			}
		}

		got = append(got, out.Messages...)
	}

	return got
}

// answered reports whether an unrecorded call got an answer: none, or an
// error answer. A call that got no answer sets the session's fatal error.
func (s *Session) answered(op string, err error) bool {
	if err == nil {
		return true
	}

	if _, ok := errors.AsType[smithy.APIError](err); ok {
		return false
	}

	if s.fatal == nil {
		s.fatal = fmt.Errorf("%w: side %s, %s: %w", errNoAnswer, s.side.label, op, err)
	}

	return false
}

// count is a drain condition: n messages read.
func count(n int) func([]types.Message) bool {
	return func(got []types.Message) bool { return len(got) >= n }
}

// received records what drain read from a standard queue as a fact named
// name: each message as the SQS rules normalize a ReceiveMessage answer,
// sorted, since a standard queue answers in no fixed order.
func received(s *Session, name string, msgs []types.Message) {
	list := normalizedMessages(s, msgs)
	if xs, ok := list.([]any); ok {
		sortList(xs)
	}

	s.fact(name, list)
}

// receivedInOrder is received in the order msgs holds, for a FIFO queue.
func receivedInOrder(s *Session, name string, msgs []types.Message) {
	s.fact(name, normalizedMessages(s, msgs))
}

func normalizedMessages(s *Session, msgs []types.Message) any {
	tree := s.normalize(serviceSQS, opReceiveMessage, toTree(&sqs.ReceiveMessageOutput{Messages: msgs}))
	list, _ := lookup(tree, "Messages")

	return list
}

// sqsRules is SQS's normalization (normalize.go), anchored to the members of
// a ReceiveMessage answer. Every body is JSON, so a member's wire path is its
// decoded path.
var sqsRules = &serviceRules{
	fields: []rule{
		resultRule([]string{opReceiveMessage}, []string{"Messages.MessageId", "Messages.ReceiptHandle"}, replace,
			"a random id SQS chooses per message and per receive; the id SNS gave the message is in the body"),
		resultRule([]string{opReceiveMessage}, []string{"Messages.MD5OfBody"}, replace,
			"a digest of a body that holds random members (the envelope's timestamp and signature); "+
				"the SDK checks it against the body on its own side, and the body is compared"),
		resultRule([]string{opReceiveMessage}, []string{
			"Messages.Attributes.SentTimestamp", "Messages.Attributes.ApproximateFirstReceiveTimestamp",
		}, replace, "the clock at the send and at the first receive"),
		resultRule([]string{opReceiveMessage}, []string{"Messages.Attributes.SenderId"}, replace,
			"the account SNS sent the message as: AWS sends as SNS's own principal, which every aws.validated "+
				"SNS snapshot replaces with <sender-id>; LocalStack sends a Publish to a queue in another account "+
				"as its default account and a PublishBatch as the queue's, gostack both as the queue's"),
		resultRule([]string{opReceiveMessage}, []string{"Messages.Attributes.SequenceNumber"}, replace,
			"a per-queue counter of a FIFO queue, which each server starts from its own clock"),
		{
			ops: []string{opReceiveMessage}, members: []string{"Messages.Body"}, labelled: snsEnvelope,
			why: "the JSON envelope SNS sends a subscriber that is not raw, compared as its value, members " +
				"in any order: its MessageId is written as the label of the case's publish that answered it " +
				"(" + whyMessageIDShort + "), its Timestamp, Signature and SequenceNumber are normalized, and " +
				"the random tail of the subscription ARN in its UnsubscribeURL is replaced; a raw body is " +
				"compared as sent",
		},
	},
	headers: []header{
		contentTypeHeader,
		requestIDHeader,
	},
}

// whyMessageIDShort says what the label of a published message checks.
const whyMessageIDShort = "so a message must reach the queue with the id its publish answered"

// snsEnvelope rewrites a body that is an SNS envelope, a JSON object with a
// Type and a TopicArn, as that object with its random members normalized and
// its MessageId labelled. Any other body is compared as sent.
func snsEnvelope(l labels, v any) any {
	body, ok := v.(string)
	if !ok {
		return v
	}

	var doc map[string]any

	err := json.Unmarshal([]byte(body), &doc)
	if err != nil || doc["Type"] == nil || doc["TopicArn"] == nil {
		return v
	}

	for k, member := range doc {
		switch k {
		case memberMessageID:
			doc[k] = labelled(l, member)
		case "Timestamp", "Signature", "SequenceNumber":
			doc[k] = normalized
		case "UnsubscribeURL":
			if u, isString := member.(string); isString {
				doc[k] = snsMessage(l, u)
			}
		default:
		}
	}

	return doc
}
