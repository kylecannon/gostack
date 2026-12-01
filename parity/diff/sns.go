package main

import (
	"context"
	"fmt"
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

// snsCorpus is SNS's corpus: hand-written cases only. A case that lists
// what a whole region holds (ListTopics, ListSubscriptions,
// ListPlatformApplications, GetSMSAttributes) runs in a region of its own,
// since the other cases run concurrently in region.
func snsCorpus(corpusOptions) *corpus {
	c := &corpus{service: serviceSNS, warm: warmSNS}
	c.cases = append(c.cases, snsTopicCases()...)
	c.cases = append(c.cases, snsSubscriptionCases()...)
	c.cases = append(c.cases, snsPublishCases()...)
	c.cases = append(c.cases, snsPlatformCases()...)
	c.cases = append(c.cases, snsSMSCases()...)

	return c
}

// warmSNS waits until both sides answer ListTopics. Nothing is recorded.
func warmSNS(ctx context.Context, a, b *side) error {
	for _, sd := range []*side{a, b} {
		deadline := time.Now().Add(warmTimeout)

		for {
			_, err := sd.sns.ListTopics(ctx, &sns.ListTopicsInput{})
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
	_, _ = call(ctx, s, "CreateTopic", in, s.side.sns.CreateTopic)
}

func deleteTopic(ctx context.Context, s *Session, arn string) {
	_, _ = call(ctx, s, "DeleteTopic", &sns.DeleteTopicInput{TopicArn: aws.String(arn)}, s.side.sns.DeleteTopic)
}

func topicAttributes(ctx context.Context, s *Session, arn string) {
	_, _ = call(ctx, s, "GetTopicAttributes", &sns.GetTopicAttributesInput{TopicArn: aws.String(arn)},
		s.side.sns.GetTopicAttributes)
}

func setTopicAttribute(ctx context.Context, s *Session, arn, name string, value *string) {
	_, _ = call(ctx, s, "SetTopicAttributes", &sns.SetTopicAttributesInput{
		TopicArn: aws.String(arn), AttributeName: aws.String(name), AttributeValue: value,
	}, s.side.sns.SetTopicAttributes)
}

// topicCase is a case with a topic of its own, named from the case: setup
// creates it with attrs (a FIFO topic when the name is given the .fifo
// suffix through fifo), teardown deletes it.
func topicCase(name string, attrs map[string]string, body func(ctx context.Context, s *Session, arn string)) *Case {
	topic := snsName(name)
	if attrs["FifoTopic"] == "true" {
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
	out, _ := call(ctx, s, "Subscribe", in, s.side.sns.Subscribe)

	return out
}

// subscriptionARN is the ARN a Subscribe answered, or a made-up one when it
// answered none, so the case goes on and the next call still compares.
func subscriptionARN(out *sns.SubscribeOutput, topic string) string {
	if out == nil || out.SubscriptionArn == nil {
		return topic + ":00000000-0000-0000-0000-000000000000"
	}

	return *out.SubscriptionArn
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
