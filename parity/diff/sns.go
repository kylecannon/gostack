package main

import (
	"cmp"
	"context"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sns/types"
)

const (
	// serviceSNS is the service name the corpus, the rules and the known file use.
	serviceSNS = "sns"
	// account is the account both images give the harness's credentials.
	account = "000000000000"
)

// Operation, attribute and protocol names the cases send more than once.
const (
	opPublish          = "Publish"
	opPublishBatch     = "PublishBatch"
	opGetSubAttributes = "GetSubscriptionAttributes"
	opOptedOut         = "ListPhoneNumbersOptedOut"
	attrDisplayName    = "DisplayName"
	attrFifoTopic      = "FifoTopic"
	attrContentDedup   = "ContentBasedDeduplication"
	attrRawDelivery    = "RawMessageDelivery"
	attrFilterPolicy   = "FilterPolicy"
	attrFilterScope    = "FilterPolicyScope"
	attrRedrivePolicy  = "RedrivePolicy"
	attrCredential     = "PlatformCredential"
	attrPrincipal      = "PlatformPrincipal"
	attrSMSType        = "DefaultSMSType"
	attrUnknown        = "Nope"
	valTrue            = "true"
	valFalse           = "false"
	protoSQS           = "sqs"
)

// AWS's documented limits, which the cases probe at and one past.
const (
	topicNameMax    = 256
	tagKeyMax       = 128
	tagValueMax     = 256
	tagsMax         = 50
	subjectMax      = 100
	messageMax      = 256 * 1024
	attrNameMax     = 256
	messageAttrsMax = 10
	batchIDMax      = 80
	batchEntriesMax = 10
	fifoIDMax       = 128
)

var _ = register(&harnessService{
	name:    serviceSNS,
	corpus:  snsCorpus,
	rules:   snsRules,
	warm:    warmSNS,
	client:  func(cfg aws.Config) any { return sns.NewFromConfig(cfg) },
	options: reflect.TypeFor[sns.Options](),
})

// sns is the side's SNS client.
func (sd *side) sns() *sns.Client {
	c, _ := sd.clients[serviceSNS].(*sns.Client)

	return c
}

// snsCorpus is SNS's corpus: hand-written cases only. A case that lists
// what a whole region holds (ListTopics, ListSubscriptions,
// ListPlatformApplications, GetSMSAttributes) runs in a region of its own,
// since the other cases run concurrently in region.
func snsCorpus(opts corpusOptions) *corpus {
	c := &corpus{}
	c.cases = append(c.cases, snsTopicCases()...)
	c.cases = append(c.cases, snsSubscriptionCases()...)
	c.cases = append(c.cases, snsPublishCases()...)
	c.cases = append(c.cases, snsPlatformCases()...)
	c.cases = append(c.cases, snsSMSCases()...)
	c.cases = append(c.cases, snsDeliveryCases()...)
	c.cases = append(c.cases, snsPageCases()...)
	c.cases = append(c.cases, snsFilterCases(opts)...)

	return c
}

// warmSNS waits until both sides answer ListTopics. Nothing is recorded.
func warmSNS(ctx context.Context, a, b *side) error {
	for _, sd := range []*side{a, b} {
		deadline := time.Now().Add(warmTimeout)

		for {
			_, err := sd.sns().ListTopics(ctx, &sns.ListTopicsInput{})
			if err == nil {
				break
			}

			if time.Now().After(deadline) || ctx.Err() != nil {
				return fmt.Errorf("side %s never answered ListTopics: %w", sd.label, err)
			}

			select {
			case <-ctx.Done():
			case <-time.After(pollInterval):
			}
		}
	}

	return nil
}

// snsFn is the shape of an SNS client method.
type snsFn[I, O any] = func(context.Context, *I, ...func(*sns.Options)) (*O, error)

// inRegion sends fn's calls to another region than the side's default.
func inRegion[I, O any](r string, fn snsFn[I, O]) snsFn[I, O] {
	return func(ctx context.Context, in *I, opts ...func(*sns.Options)) (*O, error) {
		return fn(ctx, in, append(opts, func(o *sns.Options) { o.Region = r })...)
	}
}

// snsName derives a resource name from a case name, so each concurrent case
// has its own topic and both sides use the same name.
func snsName(caseName string) string {
	name := strings.TrimPrefix(caseName, serviceSNS+"/")

	return "t-" + strings.NewReplacer("/", "-", "=", "-", " ", "-", ".", "-").Replace(name)
}

// topicARN is the ARN of a topic named name in region r.
func topicARN(r, name string) string { return "arn:aws:sns:" + r + ":" + account + ":" + name }

func createTopic(ctx context.Context, s *Session, in *sns.CreateTopicInput) {
	_, _ = call(ctx, s, "CreateTopic", in, s.side.sns().CreateTopic)
}

// topicARNOf is the ARN a CreateTopic answered, "" for none.
func topicARNOf(out *sns.CreateTopicOutput) string {
	if out == nil {
		return ""
	}

	return aws.ToString(out.TopicArn)
}

func deleteTopic(ctx context.Context, s *Session, arn string) {
	_, _ = call(ctx, s, "DeleteTopic", &sns.DeleteTopicInput{TopicArn: aws.String(arn)}, s.side.sns().DeleteTopic)
}

func topicAttributes(ctx context.Context, s *Session, arn string) {
	_, _ = call(ctx, s, "GetTopicAttributes", &sns.GetTopicAttributesInput{TopicArn: aws.String(arn)},
		s.side.sns().GetTopicAttributes)
}

func setTopicAttribute(ctx context.Context, s *Session, arn, name string, value *string) {
	_, _ = call(ctx, s, "SetTopicAttributes", &sns.SetTopicAttributesInput{
		TopicArn: aws.String(arn), AttributeName: aws.String(name), AttributeValue: value,
	}, s.side.sns().SetTopicAttributes)
}

// topicCase is a case with a topic of its own, named from the case: setup
// creates it with attrs (a FIFO topic when the name is given the .fifo
// suffix through fifo), teardown deletes it.
func topicCase(name string, attrs map[string]string, body func(ctx context.Context, s *Session, arn string)) *Case {
	topic := snsName(name)
	if attrs[attrFifoTopic] == valTrue {
		topic += ".fifo"
	}

	arn := topicARN(region, topic)

	return &Case{
		Name: name,
		Setup: func(ctx context.Context, s *Session) {
			createTopic(ctx, s, &sns.CreateTopicInput{Name: aws.String(topic), Attributes: attrs})
		},
		Body:     func(ctx context.Context, s *Session) { body(ctx, s, arn) },
		Teardown: func(ctx context.Context, s *Session) { deleteTopic(ctx, s, arn) },
	}
}

func subscribe(ctx context.Context, s *Session, in *sns.SubscribeInput) *sns.SubscribeOutput {
	out, _ := call(ctx, s, "Subscribe", in, s.side.sns().Subscribe)

	return out
}

// subscribeSetup subscribes as a setup call and answers the subscription's
// ARN, or a made-up one when the Subscribe answered none: a refusal, or an
// answer that is no ARN ("pending confirmation"). A Subscribe the later calls
// need runs as setup, so either on both sides stops the run (setupFailure);
// one side alone goes on with the made-up ARN, and the calls after it show
// the difference.
func subscribeSetup(ctx context.Context, s *Session, in *sns.SubscribeInput) string {
	arn := s.setup(func() string {
		out := subscribe(ctx, s, in)
		if out == nil || !strings.HasPrefix(aws.ToString(out.SubscriptionArn), "arn:") {
			return ""
		}

		return *out.SubscriptionArn
	})

	return cmp.Or(arn, aws.ToString(in.TopicArn)+":00000000-0000-0000-0000-000000000000")
}

func queueARN(name string) string { return "arn:aws:sqs:" + region + ":" + account + ":" + name }

func strAttr(v string) types.MessageAttributeValue {
	return types.MessageAttributeValue{DataType: aws.String("String"), StringValue: aws.String(v)}
}

func tag(k, v string) types.Tag { return types.Tag{Key: aws.String(k), Value: aws.String(v)} }

// tags makes n tags k0=v0 ... k<n-1>=v<n-1>.
func tags(n int) []types.Tag {
	out := make([]types.Tag, n)
	for i := range out {
		out[i] = tag(fmt.Sprintf("k%d", i), fmt.Sprintf("v%d", i))
	}

	return out
}

func tagResource(ctx context.Context, s *Session, arn string, ts []types.Tag) {
	_, _ = call(ctx, s, "TagResource", &sns.TagResourceInput{ResourceArn: aws.String(arn), Tags: ts},
		s.side.sns().TagResource)
}

func listTags(ctx context.Context, s *Session, arn string) {
	_, _ = call(ctx, s, "ListTagsForResource", &sns.ListTagsForResourceInput{ResourceArn: aws.String(arn)},
		s.side.sns().ListTagsForResource)
}

func untagResource(ctx context.Context, s *Session, arn string, keys ...string) {
	_, _ = call(ctx, s, "UntagResource", &sns.UntagResourceInput{ResourceArn: aws.String(arn), TagKeys: keys},
		s.side.sns().UntagResource)
}

func subscriptionAttributes(ctx context.Context, s *Session, arn *string) {
	_, _ = call(ctx, s, opGetSubAttributes, &sns.GetSubscriptionAttributesInput{SubscriptionArn: arn},
		s.side.sns().GetSubscriptionAttributes)
}

func setSubscriptionAttribute(ctx context.Context, s *Session, arn, name string, value *string) {
	_, _ = call(ctx, s, "SetSubscriptionAttributes", &sns.SetSubscriptionAttributesInput{
		SubscriptionArn: aws.String(arn), AttributeName: aws.String(name), AttributeValue: value,
	}, s.side.sns().SetSubscriptionAttributes)
}

func unsubscribe(ctx context.Context, s *Session, arn *string) {
	_, _ = call(ctx, s, "Unsubscribe", &sns.UnsubscribeInput{SubscriptionArn: arn}, s.side.sns().Unsubscribe)
}

func subscriptionsByTopic(ctx context.Context, s *Session, arn string) {
	_, _ = call(ctx, s, "ListSubscriptionsByTopic", &sns.ListSubscriptionsByTopicInput{TopicArn: aws.String(arn)},
		s.side.sns().ListSubscriptionsByTopic)
}

func confirm(ctx context.Context, s *Session, arn string, token *string) {
	_, _ = call(ctx, s, "ConfirmSubscription", &sns.ConfirmSubscriptionInput{TopicArn: aws.String(arn), Token: token},
		s.side.sns().ConfirmSubscription)
}

func publish(ctx context.Context, s *Session, in *sns.PublishInput) {
	_, _ = call(ctx, s, opPublish, in, s.side.sns().Publish)
}

// message is a Publish to arn of a one-letter message, with opts applied.
func message(arn string, opts ...func(*sns.PublishInput)) *sns.PublishInput {
	in := &sns.PublishInput{TopicArn: aws.String(arn), Message: aws.String("m")}
	for _, o := range opts {
		o(in)
	}

	return in
}

func publishBatch(ctx context.Context, s *Session, arn string, entries ...types.PublishBatchRequestEntry) {
	_, _ = call(ctx, s, opPublishBatch,
		&sns.PublishBatchInput{TopicArn: aws.String(arn), PublishBatchRequestEntries: entries}, s.side.sns().PublishBatch)
}

func entry(id, msg string) types.PublishBatchRequestEntry {
	return types.PublishBatchRequestEntry{Id: aws.String(id), Message: aws.String(msg)}
}

// snsRules is SNS's normalization (normalize.go).
var snsRules = &serviceRules{
	fields: []rule{
		{
			paths: []string{"*Response.ResponseMetadata.RequestId", "ErrorResponse.RequestId"}, apply: replace,
			why: "a random id per request, in the XML body",
		},
		{ops: []string{opPublish}, members: []string{memberMessageID}, labelled: labelled, why: whyMessageID},
		{ops: []string{opPublishBatch}, members: []string{"Successful.MessageId"}, labelled: labelled, why: whyMessageID},
		resultRule([]string{opPublish}, []string{"SequenceNumber"}, replace, whySequence),
		resultRule([]string{opPublishBatch}, []string{"Successful.SequenceNumber"}, replace, whySequence),
		resultRule([]string{
			"Subscribe", "ConfirmSubscription", "Unsubscribe", opGetSubAttributes, "SetSubscriptionAttributes",
		}, []string{"SubscriptionArn"}, arnTail(":"), whySubscriptionARN),
		resultRule([]string{"ListSubscriptions", "ListSubscriptionsByTopic"}, []string{"Subscriptions.SubscriptionArn"},
			arnTail(":"), whySubscriptionARN),
		resultRule([]string{opGetSubAttributes}, []string{"Attributes.SubscriptionArn"},
			arnTail(":"), whySubscriptionARN),
		resultRule([]string{"CreatePlatformEndpoint", "GetEndpointAttributes", "SetEndpointAttributes", "DeleteEndpoint"},
			[]string{"EndpointArn"}, arnTail("/"), whyEndpointARN),
		resultRule([]string{"ListEndpointsByPlatformApplication"}, []string{"Endpoints.EndpointArn"},
			arnTail("/"), whyEndpointARN),
		resultRule([]string{opPublish}, []string{"TargetArn"}, arnTail("/"),
			"a platform endpoint ARN, which "+whyEndpointARN+"; a topic ARN has no '/' and is compared whole"),
		resultRule([]string{
			"ListTopics", "ListSubscriptions", "ListSubscriptionsByTopic", "ListPlatformApplications",
			"ListEndpointsByPlatformApplication",
		}, []string{memberNextToken}, replace, whyContinuation),
		resultRule([]string{opOptedOut}, []string{memberNextToken}, replace, whyContinuation),
		resultRule([]string{"GetTopicAttributes", opGetSubAttributes}, []string{"Attributes.*Policy"},
			canonicalJSON, "a JSON document in a string, compared as its value: LocalStack writes Python's "+
				"json.dumps spacing and member order, and AWS documents neither"),
	},
	headers: []header{
		contentTypeHeader,
		requestIDHeader,
	},
	wire: map[string]map[string]string{
		"CheckIfPhoneNumberIsOptedOut": {"IsOptedOut": "isOptedOut"},
		"GetSMSAttributes":             {"Attributes": "attributes"},
		opOptedOut:                     {"PhoneNumbers": "phoneNumbers", memberNextToken: "nextToken"},
	},
	message: snsMessage,
	messageWhy: "the random UUID a subscription or platform endpoint ARN ends with is replaced; " +
		"the rest of the message is compared",
	created: snsCreated,
}

// memberMessageID is the id of a published or received message.
const memberMessageID = "MessageId"

// snsCreated names the messages a Publish or PublishBatch answered: "msg"
// for a Publish, "msg/<entry id>" for each successful batch entry.
func snsCreated(op string, out any) []createdID {
	switch o := out.(type) {
	case *sns.PublishOutput:
		if op == opPublish && o != nil {
			return []createdID{{id: aws.ToString(o.MessageId), noun: "msg"}}
		}
	case *sns.PublishBatchOutput:
		if op != opPublishBatch || o == nil {
			return nil
		}

		ids := make([]createdID, 0, len(o.Successful))
		for _, e := range o.Successful {
			ids = append(ids, createdID{id: aws.ToString(e.MessageId), noun: "msg/" + aws.ToString(e.Id)})
		}

		return ids
	default:
	}

	return nil
}

// The reasons the SNS rules share.
const (
	whyMessageID = "a random UUID per message, written as the label of the case's call that answered it, " +
		"<msg@#N> (<msg/<entry id>@#N> for a batch entry), so the message SNS delivers to a queue " +
		"must carry the id its publish answered; an id no call of the case answered is normalized"
	whySequence        = "a per-process counter that concurrent cases draw from in any order"
	whySubscriptionARN = "ends with a random UUID chosen at Subscribe; the topic part is checked"
	whyEndpointARN     = "ends with a random UUID chosen at CreatePlatformEndpoint; the application part is checked"
	whyContinuation    = "an opaque continuation token; each server encodes its own"
)

// snsARNTail is the random UUID an SNS subscription ARN
// (arn:aws:sns:<region>:<account>:<topic>:<uuid>) or platform endpoint ARN
// (...:<account>:endpoint/<platform>/<application>/<uuid>) ends with, anchored
// at both ends: the topic or application part must be there, and the UUID
// must end the ARN. A topic named like a UUID, or a UUID that runs on into
// more of a name, is compared.
var snsARNTail = regexp.MustCompile(
	`(arn:aws:sns:[a-z0-9-]+:[0-9]{12}:(?:[A-Za-z0-9_.-]+:|endpoint/[A-Za-z0-9_]+/[A-Za-z0-9_.-]+/))` +
		`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}([^A-Za-z0-9_-]|$)`)

// snsMessage replaces the random tail of each subscription or endpoint ARN an
// error message names ("Endpoint <arn> already exists ..."), as the ARN rules
// do in a member; the rest of the message is compared.
func snsMessage(_ labels, msg string) string {
	return snsARNTail.ReplaceAllString(msg, "${1}"+normalized+"${2}")
}
