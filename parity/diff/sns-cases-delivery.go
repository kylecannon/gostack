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
	return []*Case{subSQSCase(), subAttributesCase(), subProtocolsCase(), subListCase()}
}

func subSQSCase() *Case {
	return topicCase("sns/sub/sqs", nil, func(ctx context.Context, s *Session, arn string) {
		q := queueARN("q-sub-sqs")

		var out *sns.SubscribeOutput

		s.setup(func() {
			out = subscribe(ctx, s, &sns.SubscribeInput{
				TopicArn: aws.String(arn), Protocol: aws.String(protoSQS), Endpoint: aws.String(q),
			})
		})

		sub := subscriptionARN(out, arn)

		subscriptionAttributes(ctx, s, aws.String(sub))

		for _, kv := range [][2]string{
			{attrRawDelivery, valTrue},
			{attrRawDelivery, "yes"},
			{attrFilterPolicy, `{"color":["red"]}`},
			{attrFilterScope, "MessageBody"},
			{attrFilterScope, "Nowhere"},
			{attrFilterPolicy, `{"color":"red"}`},
			{attrFilterPolicy, `not json`},
			{attrRedrivePolicy, `{"deadLetterTargetArn":"` + queueARN("q-dlq") + `"}`},
			{attrRedrivePolicy, `{"deadLetterTargetArn":"nope"}`},
			{"DeliveryPolicy", `{"healthyRetryPolicy":{"numRetries":3}}`},
			{"SubscriptionRoleArn", "arn:aws:iam::000000000000:role/r"},
			{"Owner", "111111111111"},
			{attrUnknown, "x"},
		} {
			setSubscriptionAttribute(ctx, s, sub, kv[0], aws.String(kv[1]))
		}

		setSubscriptionAttribute(ctx, s, sub, attrFilterPolicy, nil)
		subscriptionAttributes(ctx, s, aws.String(sub))
		subscribe(ctx, s, &sns.SubscribeInput{
			TopicArn: aws.String(arn), Protocol: aws.String(protoSQS), Endpoint: aws.String(q),
		})
		subscribe(ctx, s, &sns.SubscribeInput{
			TopicArn: aws.String(arn), Protocol: aws.String(protoSQS), Endpoint: aws.String(q),
			Attributes: map[string]string{attrRawDelivery: valFalse},
		})
		subscriptionsByTopic(ctx, s, arn)
		unsubscribe(ctx, s, aws.String(sub))
		unsubscribe(ctx, s, aws.String(sub))
		subscriptionAttributes(ctx, s, aws.String(sub))
		subscriptionAttributes(ctx, s, aws.String("not-an-arn"))
	})
}

func subAttributesCase() *Case {
	return topicCase("sns/sub/attributes", nil, func(ctx context.Context, s *Session, arn string) {
		for _, attrs := range []map[string]string{
			{attrRawDelivery: valTrue, attrFilterPolicy: `{"a":["b"]}`, attrFilterScope: "MessageAttributes"},
			{attrFilterPolicy: `{"a":{"b":["c"]}}`, attrFilterScope: "MessageBody"},
			{attrFilterPolicy: `{"a":{"b":["c"]}}`},
			{attrFilterPolicy: `{"a":[{"numeric":[">",1,"<"]}]}`},
			{attrFilterPolicy: `{"a":[{"prefix":"x"}],"b":[{"anything-but":["y"]}],"c":[{"exists":true}]}`},
			{attrFilterPolicy: `{"$or":[{"a":["x"]},{"b":["y"]}]}`},
			{attrFilterPolicy: `[]`},
			{attrRedrivePolicy: `[]`},
			{"Unknown": "1"},
			{"ReplayPolicy": "{}"},
		} {
			out := subscribe(ctx, s, &sns.SubscribeInput{
				TopicArn: aws.String(arn), Protocol: aws.String(protoSQS),
				Endpoint: aws.String(queueARN("q-attrs-" + strings.Repeat("x", len(attrs)))), Attributes: attrs,
				ReturnSubscriptionArn: true,
			})
			if out != nil && out.SubscriptionArn != nil {
				subscriptionAttributes(ctx, s, out.SubscriptionArn)
				unsubscribe(ctx, s, out.SubscriptionArn)
			}
		}
	})
}

func subProtocolsCase() *Case {
	return topicCase("sns/sub/protocols", nil, func(ctx context.Context, s *Session, arn string) {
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
			{protoSQS, "not-an-arn"},
			{"carrier-pigeon", "x"},
			{"", "x"},
			{protoSQS, ""},
		} {
			in := &sns.SubscribeInput{TopicArn: aws.String(arn), Protocol: aws.String(pe[0])}
			if pe[1] != "" {
				in.Endpoint = aws.String(pe[1])
			}

			subscribe(ctx, s, in)
		}

		missing := topicARN(region, "t-sub-missing")
		subscribe(ctx, s, &sns.SubscribeInput{
			TopicArn: aws.String(arn), Protocol: aws.String("http"), Endpoint: aws.String(unreachable),
			ReturnSubscriptionArn: true,
		})
		subscribe(ctx, s, &sns.SubscribeInput{
			TopicArn: aws.String(missing), Protocol: aws.String(protoSQS), Endpoint: aws.String(queueARN("q")),
		})
		confirm(ctx, s, arn, aws.String("0123abcd"))
		confirm(ctx, s, arn, aws.String("not-hex"))
		confirm(ctx, s, arn, nil)
		subscriptionsByTopic(ctx, s, arn)
		subscriptionsByTopic(ctx, s, missing)
	})
}

func subListCase() *Case {
	return &Case{
		Name: "sns/sub/list",
		Body: func(ctx context.Context, s *Session) {
			create := inRegion(regionListSubs, s.side.sns().CreateTopic)
			sub := inRegion(regionListSubs, s.side.sns().Subscribe)
			list := inRegion(regionListSubs, s.side.sns().ListSubscriptions)
			arn := topicARN(regionListSubs, "t-sub-list")

			_, _ = call(ctx, s, "ListSubscriptions", &sns.ListSubscriptionsInput{}, list)
			s.setup(func() {
				_, _ = call(ctx, s, "CreateTopic", &sns.CreateTopicInput{Name: aws.String("t-sub-list")}, create)
			})

			for _, q := range []string{"q2", "q1", "q3"} {
				_, _ = call(ctx, s, "Subscribe", &sns.SubscribeInput{
					TopicArn: aws.String(arn), Protocol: aws.String(protoSQS),
					Endpoint: aws.String("arn:aws:sqs:" + regionListSubs + ":" + account + ":" + q),
				}, sub)
			}

			_, _ = call(ctx, s, "ListSubscriptions", &sns.ListSubscriptionsInput{}, list)
			_, _ = call(ctx, s, "DeleteTopic", &sns.DeleteTopicInput{TopicArn: aws.String(arn)},
				inRegion(regionListSubs, s.side.sns().DeleteTopic))
			_, _ = call(ctx, s, "ListSubscriptions", &sns.ListSubscriptionsInput{}, list)
		},
	}
}

// snsPublishCases cover Publish and PublishBatch, to standard and FIFO
// topics, with no subscriber that receives anything.
func snsPublishCases() []*Case {
	return []*Case{publishStandardCase(), publishAttributesCase(), publishBatchCase(), publishFIFOCase()}
}

func withSubject(v string) func(*sns.PublishInput) {
	return func(in *sns.PublishInput) { in.Subject = aws.String(v) }
}

func withBody(v string) func(*sns.PublishInput) {
	return func(in *sns.PublishInput) { in.Message = aws.String(v) }
}

func withStructure(v string) func(*sns.PublishInput) {
	return func(in *sns.PublishInput) { in.MessageStructure = aws.String(v) }
}

func withGroup(v string) func(*sns.PublishInput) {
	return func(in *sns.PublishInput) { in.MessageGroupId = aws.String(v) }
}

func withDedup(v string) func(*sns.PublishInput) {
	return func(in *sns.PublishInput) { in.MessageDeduplicationId = aws.String(v) }
}

func publishStandardCase() *Case {
	return topicCase("sns/publish/standard", nil, func(ctx context.Context, s *Session, arn string) {
		for _, in := range []*sns.PublishInput{
			message(arn),
			message(arn, withSubject("s")),
			message(arn, withSubject("")),
			message(arn, withSubject("a\nb")),
			message(arn, withSubject(strings.Repeat("s", subjectMax+1))),
			{TopicArn: aws.String(arn)},
			message(arn, withBody("")),
			message(arn, withBody(strings.Repeat("m", messageMax+1))),
			message(arn, withBody(`{"default":"d"}`), withStructure("json")),
			message(arn, withBody(`{"sqs":"d"}`), withStructure("json")),
			message(arn, withBody(`not json`), withStructure("json")),
			message(arn, withStructure("xml")),
			message(arn, withGroup("g")),
			message(arn, withDedup("d")),
			message(arn, func(in *sns.PublishInput) { in.TargetArn = in.TopicArn }),
			{TargetArn: aws.String(arn), Message: aws.String("m")},
			{Message: aws.String("m")},
			message(topicARN(region, "t-pub-missing")),
			message("not-an-arn"),
		} {
			publish(ctx, s, in)
		}
	})
}

func publishAttributesCase() *Case {
	typed := func(dataType, v string) types.MessageAttributeValue {
		return types.MessageAttributeValue{DataType: aws.String(dataType), StringValue: aws.String(v)}
	}

	return topicCase("sns/publish/attributes", nil, func(ctx context.Context, s *Session, arn string) {
		withAttrs := func(attrs map[string]types.MessageAttributeValue) *sns.PublishInput {
			return message(arn, func(in *sns.PublishInput) { in.MessageAttributes = attrs })
		}

		for _, attrs := range []map[string]types.MessageAttributeValue{
			{"s": strAttr("x")},
			{"n": typed("Number", "1.5")},
			{"n": typed("Number", "abc")},
			{"b": {DataType: aws.String("Binary"), BinaryValue: []byte{1, 2, 3}}},
			{"a": typed("String.Array", `["a",1]`)},
			{"a": typed("String.Array", `not array`)},
			{"c": typed("String.custom", "x")},
			{"x": typed("Bogus", "x")},
			{"e": {DataType: aws.String("String")}},
			{"e": typed("String", "")},
			{"d": {StringValue: aws.String("x")}},
			{"AWS.reserved": strAttr("x")},
			{"bad name": strAttr("x")},
			{".dot": strAttr("x")},
			{strings.Repeat("k", attrNameMax+1): strAttr("x")},
		} {
			publish(ctx, s, withAttrs(attrs))
		}

		many := map[string]types.MessageAttributeValue{}
		for i := range messageAttrsMax + 1 {
			many[strings.Repeat("k", i+1)] = strAttr("v")
		}

		publish(ctx, s, withAttrs(many))
	})
}

func publishBatchCase() *Case {
	return topicCase("sns/publish/batch", nil, func(ctx context.Context, s *Session, arn string) {
		publishBatch(ctx, s, arn, entry("1", "a"), entry("2", "b"))
		publishBatch(ctx, s, arn)
		publishBatch(ctx, s, arn, entry("1", "a"), entry("1", "b"))
		publishBatch(ctx, s, arn, entry("bad id!", "a"))
		publishBatch(ctx, s, arn, entry(strings.Repeat("i", batchIDMax+1), "a"))
		publishBatch(ctx, s, arn, entry("1", "a"), types.PublishBatchRequestEntry{Id: aws.String("2")})

		over := make([]types.PublishBatchRequestEntry, batchEntriesMax+1)
		for i := range over {
			over[i] = entry(strings.Repeat("i", i+1), "m")
		}

		publishBatch(ctx, s, arn, over...)
		publishBatch(ctx, s, arn, types.PublishBatchRequestEntry{
			Id: aws.String("1"), Message: aws.String("m"), Subject: aws.String("s"),
			MessageAttributes: map[string]types.MessageAttributeValue{"s": strAttr("x")},
		})
		publishBatch(ctx, s, arn, types.PublishBatchRequestEntry{
			Id: aws.String("1"), Message: aws.String("m"), MessageGroupId: aws.String("g"),
		})
		publishBatch(ctx, s, topicARN(region, "t-batch-missing"), entry("1", "a"))
	})
}

func publishFIFOCase() *Case {
	return topicCase("sns/publish/fifo", map[string]string{attrFifoTopic: valTrue},
		func(ctx context.Context, s *Session, arn string) {
			for _, in := range []*sns.PublishInput{
				message(arn),
				message(arn, withGroup("g")),
				message(arn, withGroup("g"), withDedup("d")),
				message(arn, withGroup(strings.Repeat("g", fifoIDMax+1)), withDedup("d2")),
				message(arn, withGroup("g"), withDedup(strings.Repeat("d", fifoIDMax+1))),
				message(arn, withGroup("g g"), withDedup("d3")),
			} {
				publish(ctx, s, in)
			}

			publishBatch(ctx, s, arn, entry("1", "a"))
			publishBatch(ctx, s, arn, types.PublishBatchRequestEntry{
				Id: aws.String("1"), Message: aws.String("m"), MessageGroupId: aws.String("g"),
				MessageDeduplicationId: aws.String("b1"),
			})
			setTopicAttribute(ctx, s, arn, attrContentDedup, aws.String(valTrue))
			publish(ctx, s, message(arn, withGroup("g")))
		})
}
