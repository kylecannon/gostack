package main

import (
	"context"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sns/types"
)

// unreachable is an HTTP endpoint nothing listens on, so a confirmation
// request fails at once in either container.
const unreachable = "http://127.0.0.1:1/sns"

// snsSubscriptionCases cover Subscribe, the subscription attributes, the
// subscription lists, ConfirmSubscription and Unsubscribe.
func snsSubscriptionCases() []*Case {
	return []*Case{
		topicCase("sns/sub/sqs", nil, func(ctx context.Context, s *Session, arn string) {
			q := queueARN("q-sub-sqs")
			out := subscribe(ctx, s, &sns.SubscribeInput{
				TopicArn: aws.String(arn), Protocol: aws.String("sqs"), Endpoint: aws.String(q),
			})
			sub := subscriptionARN(out, arn)
			getSub := func(a string) {
				_, _ = call(ctx, s, "GetSubscriptionAttributes",
					&sns.GetSubscriptionAttributesInput{SubscriptionArn: aws.String(a)}, s.side.sns.GetSubscriptionAttributes)
			}
			setSub := func(name string, value *string) {
				_, _ = call(ctx, s, "SetSubscriptionAttributes", &sns.SetSubscriptionAttributesInput{
					SubscriptionArn: aws.String(sub), AttributeName: aws.String(name), AttributeValue: value,
				}, s.side.sns.SetSubscriptionAttributes)
			}

			getSub(sub)

			for _, kv := range [][2]string{
				{"RawMessageDelivery", "true"},
				{"RawMessageDelivery", "yes"},
				{"FilterPolicy", `{"color":["red"]}`},
				{"FilterPolicyScope", "MessageBody"},
				{"FilterPolicyScope", "Nowhere"},
				{"FilterPolicy", `{"color":"red"}`},
				{"FilterPolicy", `not json`},
				{"RedrivePolicy", `{"deadLetterTargetArn":"` + queueARN("q-dlq") + `"}`},
				{"RedrivePolicy", `{"deadLetterTargetArn":"nope"}`},
				{"DeliveryPolicy", `{"healthyRetryPolicy":{"numRetries":3}}`},
				{"SubscriptionRoleArn", "arn:aws:iam::000000000000:role/r"},
				{"Owner", "111111111111"},
				{"Nope", "x"},
			} {
				setSub(kv[0], aws.String(kv[1]))
			}

			setSub("FilterPolicy", nil)
			getSub(sub)
			subscribe(ctx, s, &sns.SubscribeInput{
				TopicArn: aws.String(arn), Protocol: aws.String("sqs"), Endpoint: aws.String(q),
			})
			subscribe(ctx, s, &sns.SubscribeInput{
				TopicArn: aws.String(arn), Protocol: aws.String("sqs"), Endpoint: aws.String(q),
				Attributes: map[string]string{"RawMessageDelivery": "false"},
			})
			_, _ = call(ctx, s, "ListSubscriptionsByTopic",
				&sns.ListSubscriptionsByTopicInput{TopicArn: aws.String(arn)}, s.side.sns.ListSubscriptionsByTopic)
			_, _ = call(ctx, s, "Unsubscribe", &sns.UnsubscribeInput{SubscriptionArn: aws.String(sub)},
				s.side.sns.Unsubscribe)
			_, _ = call(ctx, s, "Unsubscribe", &sns.UnsubscribeInput{SubscriptionArn: aws.String(sub)},
				s.side.sns.Unsubscribe)
			getSub(sub)
			getSub("not-an-arn")
		}),
		topicCase("sns/sub/attributes", nil, func(ctx context.Context, s *Session, arn string) {
			for _, attrs := range []map[string]string{
				{"RawMessageDelivery": "true", "FilterPolicy": `{"a":["b"]}`, "FilterPolicyScope": "MessageAttributes"},
				{"FilterPolicy": `{"a":{"b":["c"]}}`, "FilterPolicyScope": "MessageBody"},
				{"FilterPolicy": `{"a":{"b":["c"]}}`},
				{"FilterPolicy": `{"a":[{"numeric":[">",1,"<"]}]}`},
				{"FilterPolicy": `{"a":[{"prefix":"x"}],"b":[{"anything-but":["y"]}],"c":[{"exists":true}]}`},
				{"FilterPolicy": `{"$or":[{"a":["x"]},{"b":["y"]}]}`},
				{"FilterPolicy": `[]`},
				{"RedrivePolicy": `[]`},
				{"Unknown": "1"},
				{"ReplayPolicy": "{}"},
			} {
				out := subscribe(ctx, s, &sns.SubscribeInput{
					TopicArn: aws.String(arn), Protocol: aws.String("sqs"),
					Endpoint: aws.String(queueARN("q-attrs-" + strings.Repeat("x", len(attrs)))), Attributes: attrs,
					ReturnSubscriptionArn: true,
				})
				if out != nil && out.SubscriptionArn != nil {
					_, _ = call(ctx, s, "GetSubscriptionAttributes",
						&sns.GetSubscriptionAttributesInput{SubscriptionArn: out.SubscriptionArn},
						s.side.sns.GetSubscriptionAttributes)
					_, _ = call(ctx, s, "Unsubscribe", &sns.UnsubscribeInput{SubscriptionArn: out.SubscriptionArn},
						s.side.sns.Unsubscribe)
				}
			}
		}),
		topicCase("sns/sub/protocols", nil, func(ctx context.Context, s *Session, arn string) {
			for _, pe := range [][2]string{
				{"http", unreachable},
				{"https", "https://127.0.0.1:1/sns"},
				{"http", "not a url"},
				{"https", unreachable},
				{"email", "someone@example.com"},
				{"email-json", "someone@example.com"},
				{"sms", "+15555550100"},
				{"sms", "not-a-number"},
				{"lambda", "arn:aws:lambda:us-east-1:000000000000:function:f"},
				{"firehose", "arn:aws:firehose:us-east-1:000000000000:deliverystream/d"},
				{"sqs", "not-an-arn"},
				{"carrier-pigeon", "x"},
				{"", "x"},
				{"sqs", ""},
			} {
				in := &sns.SubscribeInput{TopicArn: aws.String(arn), Protocol: aws.String(pe[0])}
				if pe[1] != "" {
					in.Endpoint = aws.String(pe[1])
				}

				subscribe(ctx, s, in)
			}

			subscribe(ctx, s, &sns.SubscribeInput{
				TopicArn: aws.String(arn), Protocol: aws.String("http"), Endpoint: aws.String(unreachable),
				ReturnSubscriptionArn: true,
			})
			subscribe(ctx, s, &sns.SubscribeInput{
				TopicArn: aws.String(topicARN(region, "t-sub-missing")), Protocol: aws.String("sqs"),
				Endpoint: aws.String(queueARN("q")),
			})
			_, _ = call(ctx, s, "ConfirmSubscription",
				&sns.ConfirmSubscriptionInput{TopicArn: aws.String(arn), Token: aws.String("0123abcd")},
				s.side.sns.ConfirmSubscription)
			_, _ = call(ctx, s, "ConfirmSubscription",
				&sns.ConfirmSubscriptionInput{TopicArn: aws.String(arn), Token: aws.String("not-hex")},
				s.side.sns.ConfirmSubscription)
			_, _ = call(ctx, s, "ConfirmSubscription", &sns.ConfirmSubscriptionInput{TopicArn: aws.String(arn)},
				s.side.sns.ConfirmSubscription)
			_, _ = call(ctx, s, "ListSubscriptionsByTopic",
				&sns.ListSubscriptionsByTopicInput{TopicArn: aws.String(arn)}, s.side.sns.ListSubscriptionsByTopic)
			_, _ = call(ctx, s, "ListSubscriptionsByTopic",
				&sns.ListSubscriptionsByTopicInput{TopicArn: aws.String(topicARN(region, "t-sub-missing"))},
				s.side.sns.ListSubscriptionsByTopic)
		}),
		{
			Name: "sns/sub/list",
			Body: func(ctx context.Context, s *Session) {
				create := inRegion(regionListSubs, s.side.sns.CreateTopic)
				sub := inRegion(regionListSubs, s.side.sns.Subscribe)
				list := inRegion(regionListSubs, s.side.sns.ListSubscriptions)
				arn := topicARN(regionListSubs, "t-sub-list")

				_, _ = call(ctx, s, "ListSubscriptions", &sns.ListSubscriptionsInput{}, list)
				_, _ = call(ctx, s, "CreateTopic", &sns.CreateTopicInput{Name: aws.String("t-sub-list")}, create)

				for _, q := range []string{"q2", "q1", "q3"} {
					_, _ = call(ctx, s, "Subscribe", &sns.SubscribeInput{
						TopicArn: aws.String(arn), Protocol: aws.String("sqs"),
						Endpoint: aws.String("arn:aws:sqs:" + regionListSubs + ":" + account + ":" + q),
					}, sub)
				}

				_, _ = call(ctx, s, "ListSubscriptions", &sns.ListSubscriptionsInput{}, list)
				_, _ = call(ctx, s, "DeleteTopic", &sns.DeleteTopicInput{TopicArn: aws.String(arn)},
					inRegion(regionListSubs, s.side.sns.DeleteTopic))
				_, _ = call(ctx, s, "ListSubscriptions", &sns.ListSubscriptionsInput{}, list)
			},
		},
	}
}

// snsPublishCases cover Publish and PublishBatch, to standard and FIFO
// topics, with no subscriber that receives anything.
func snsPublishCases() []*Case {
	publish := func(ctx context.Context, s *Session, in *sns.PublishInput) {
		_, _ = call(ctx, s, "Publish", in, s.side.sns.Publish)
	}
	batch := func(ctx context.Context, s *Session, arn string, entries ...types.PublishBatchRequestEntry) {
		_, _ = call(ctx, s, "PublishBatch",
			&sns.PublishBatchInput{TopicArn: aws.String(arn), PublishBatchRequestEntries: entries}, s.side.sns.PublishBatch)
	}
	entry := func(id, msg string) types.PublishBatchRequestEntry {
		return types.PublishBatchRequestEntry{Id: aws.String(id), Message: aws.String(msg)}
	}

	return []*Case{
		topicCase("sns/publish/standard", nil, func(ctx context.Context, s *Session, arn string) {
			a := aws.String(arn)
			publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String("m")})
			publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String("m"), Subject: aws.String("s")})
			publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String("m"), Subject: aws.String("")})
			publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String("m"), Subject: aws.String("a\nb")})
			publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String("m"), Subject: aws.String(strings.Repeat("s", 101))})
			publish(ctx, s, &sns.PublishInput{TopicArn: a})
			publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String("")})
			publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String(strings.Repeat("m", 262145))})
			publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String(`{"default":"d"}`), MessageStructure: aws.String("json")})
			publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String(`{"sqs":"d"}`), MessageStructure: aws.String("json")})
			publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String(`not json`), MessageStructure: aws.String("json")})
			publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String("m"), MessageStructure: aws.String("xml")})
			publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String("m"), MessageGroupId: aws.String("g")})
			publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String("m"), MessageDeduplicationId: aws.String("d")})
			publish(ctx, s, &sns.PublishInput{TopicArn: a, TargetArn: a, Message: aws.String("m")})
			publish(ctx, s, &sns.PublishInput{TargetArn: a, Message: aws.String("m")})
			publish(ctx, s, &sns.PublishInput{Message: aws.String("m")})
			publish(ctx, s, &sns.PublishInput{TopicArn: aws.String(topicARN(region, "t-pub-missing")), Message: aws.String("m")})
			publish(ctx, s, &sns.PublishInput{TopicArn: aws.String("not-an-arn"), Message: aws.String("m")})
		}),
		topicCase("sns/publish/attributes", nil, func(ctx context.Context, s *Session, arn string) {
			for _, attrs := range []map[string]types.MessageAttributeValue{
				{"s": strAttr("x")},
				{"n": {DataType: aws.String("Number"), StringValue: aws.String("1.5")}},
				{"n": {DataType: aws.String("Number"), StringValue: aws.String("abc")}},
				{"b": {DataType: aws.String("Binary"), BinaryValue: []byte{1, 2, 3}}},
				{"a": {DataType: aws.String("String.Array"), StringValue: aws.String(`["a",1]`)}},
				{"a": {DataType: aws.String("String.Array"), StringValue: aws.String(`not array`)}},
				{"c": {DataType: aws.String("String.custom"), StringValue: aws.String("x")}},
				{"x": {DataType: aws.String("Bogus"), StringValue: aws.String("x")}},
				{"e": {DataType: aws.String("String")}},
				{"e": {DataType: aws.String("String"), StringValue: aws.String("")}},
				{"d": {StringValue: aws.String("x")}},
				{"AWS.reserved": strAttr("x")},
				{"bad name": strAttr("x")},
				{".dot": strAttr("x")},
				{strings.Repeat("k", 257): strAttr("x")},
			} {
				publish(ctx, s, &sns.PublishInput{TopicArn: aws.String(arn), Message: aws.String("m"), MessageAttributes: attrs})
			}

			many := map[string]types.MessageAttributeValue{}
			for i := range 11 {
				many[strings.Repeat("k", i+1)] = strAttr("v")
			}

			publish(ctx, s, &sns.PublishInput{TopicArn: aws.String(arn), Message: aws.String("m"), MessageAttributes: many})
		}),
		topicCase("sns/publish/batch", nil, func(ctx context.Context, s *Session, arn string) {
			batch(ctx, s, arn, entry("1", "a"), entry("2", "b"))
			batch(ctx, s, arn)
			batch(ctx, s, arn, entry("1", "a"), entry("1", "b"))
			batch(ctx, s, arn, entry("bad id!", "a"))
			batch(ctx, s, arn, entry(strings.Repeat("i", 81), "a"))
			batch(ctx, s, arn, entry("1", "a"), types.PublishBatchRequestEntry{Id: aws.String("2")})

			eleven := make([]types.PublishBatchRequestEntry, 11)
			for i := range eleven {
				eleven[i] = entry(strings.Repeat("i", i+1), "m")
			}

			batch(ctx, s, arn, eleven...)
			batch(ctx, s, arn, types.PublishBatchRequestEntry{
				Id: aws.String("1"), Message: aws.String("m"), Subject: aws.String("s"),
				MessageAttributes: map[string]types.MessageAttributeValue{"s": strAttr("x")},
			})
			batch(ctx, s, arn, types.PublishBatchRequestEntry{
				Id: aws.String("1"), Message: aws.String("m"), MessageGroupId: aws.String("g"),
			})
			batch(ctx, s, topicARN(region, "t-batch-missing"), entry("1", "a"))
		}),
		topicCase("sns/publish/fifo", map[string]string{"FifoTopic": "true"},
			func(ctx context.Context, s *Session, arn string) {
				a := aws.String(arn)
				publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String("m")})
				publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String("m"), MessageGroupId: aws.String("g")})
				publish(ctx, s, &sns.PublishInput{
					TopicArn: a, Message: aws.String("m"), MessageGroupId: aws.String("g"), MessageDeduplicationId: aws.String("d"),
				})
				publish(ctx, s, &sns.PublishInput{
					TopicArn: a, Message: aws.String("m"), MessageGroupId: aws.String(strings.Repeat("g", 129)),
					MessageDeduplicationId: aws.String("d2"),
				})
				publish(ctx, s, &sns.PublishInput{
					TopicArn: a, Message: aws.String("m"), MessageGroupId: aws.String("g"),
					MessageDeduplicationId: aws.String(strings.Repeat("d", 129)),
				})
				publish(ctx, s, &sns.PublishInput{
					TopicArn: a, Message: aws.String("m"), MessageGroupId: aws.String("g g"), MessageDeduplicationId: aws.String("d3"),
				})
				batch(ctx, s, arn, entry("1", "a"))
				batch(ctx, s, arn, types.PublishBatchRequestEntry{
					Id: aws.String("1"), Message: aws.String("m"), MessageGroupId: aws.String("g"),
					MessageDeduplicationId: aws.String("b1"),
				})
				setTopicAttribute(ctx, s, arn, "ContentBasedDeduplication", aws.String("true"))
				publish(ctx, s, &sns.PublishInput{TopicArn: a, Message: aws.String("m"), MessageGroupId: aws.String("g")})
			}),
	}
}
