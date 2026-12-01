package main

import (
	"context"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sns/types"
)

// Regions of their own, for the cases that list a whole region.
const (
	regionListTopics = "eu-west-1"
	regionListSubs   = "eu-west-2"
	regionPlatform   = "eu-central-1"
	regionSMS        = "ap-southeast-1"
)

// snsTopicCases cover CreateTopic, the topic attributes, DeleteTopic,
// ListTopics and tags.
func snsTopicCases() []*Case {
	return []*Case{
		topicCase("sns/topic/attributes", map[string]string{"DisplayName": "d"},
			func(ctx context.Context, s *Session, arn string) {
				topicAttributes(ctx, s, arn)

				for _, kv := range [][2]string{
					{"DisplayName", "shown"},
					{"DeliveryPolicy", `{"http":{"defaultHealthyRetryPolicy":{"numRetries":5}}}`},
					{"KmsMasterKeyId", "alias/aws/sns"},
					{"SignatureVersion", "2"},
					{"TracingConfig", "Active"},
					{"Policy", `{"Version":"2012-10-17","Statement":[]}`},
					{"ContentBasedDeduplication", "true"},
					{"FifoTopic", "true"},
					{"NoSuchAttribute", "x"},
					{"SignatureVersion", "3"},
				} {
					setTopicAttribute(ctx, s, arn, kv[0], aws.String(kv[1]))
				}

				setTopicAttribute(ctx, s, arn, "DisplayName", nil)
				topicAttributes(ctx, s, arn)
			}),
		topicCase("sns/topic/create-again", map[string]string{"DisplayName": "d"},
			func(ctx context.Context, s *Session, arn string) {
				name := arn[strings.LastIndex(arn, ":")+1:]
				createTopic(ctx, s, &sns.CreateTopicInput{Name: aws.String(name)})
				createTopic(ctx, s, &sns.CreateTopicInput{
					Name: aws.String(name), Attributes: map[string]string{"DisplayName": "d"},
				})
				createTopic(ctx, s, &sns.CreateTopicInput{
					Name: aws.String(name), Attributes: map[string]string{"DisplayName": "other"},
				})
				createTopic(ctx, s, &sns.CreateTopicInput{Name: aws.String(name), Tags: []types.Tag{tag("a", "1")}})
				topicAttributes(ctx, s, arn)
			}),
		topicCase("sns/topic/fifo", map[string]string{"FifoTopic": "true", "ContentBasedDeduplication": "true"},
			func(ctx context.Context, s *Session, arn string) {
				topicAttributes(ctx, s, arn)
				setTopicAttribute(ctx, s, arn, "ContentBasedDeduplication", aws.String("false"))
				setTopicAttribute(ctx, s, arn, "FifoTopic", aws.String("false"))
				topicAttributes(ctx, s, arn)
			}),
		{
			Name: "sns/topic/names",
			Body: func(ctx context.Context, s *Session) {
				for _, in := range []*sns.CreateTopicInput{
					{},
					{Name: aws.String("")},
					{Name: aws.String("has space")},
					{Name: aws.String("has.dot")},
					{Name: aws.String(strings.Repeat("n", 257))},
					{Name: aws.String("t-names-nofifo.fifo")},
					{Name: aws.String("t-names-fifoattr"), Attributes: map[string]string{"FifoTopic": "true"}},
					{Name: aws.String("t-names-false.fifo"), Attributes: map[string]string{"FifoTopic": "false"}},
					{Name: aws.String("t-names-std"), Attributes: map[string]string{"ContentBasedDeduplication": "true"}},
					{Name: aws.String("t-names-bad"), Attributes: map[string]string{"Nope": "1"}},
				} {
					createTopic(ctx, s, in)
				}

				long := strings.Repeat("n", 256)
				createTopic(ctx, s, &sns.CreateTopicInput{Name: aws.String(long)})
				deleteTopic(ctx, s, topicARN(region, long))
			},
			Teardown: func(ctx context.Context, s *Session) {
				deleteTopic(ctx, s, topicARN(region, "t-names-nofifo.fifo"))
				deleteTopic(ctx, s, topicARN(region, "t-names-false.fifo"))
				deleteTopic(ctx, s, topicARN(region, "t-names-std"))
			},
		},
		{
			Name: "sns/topic/missing",
			Body: func(ctx context.Context, s *Session) {
				gone := topicARN(region, "t-missing")
				topicAttributes(ctx, s, gone)
				setTopicAttribute(ctx, s, gone, "DisplayName", aws.String("x"))
				deleteTopic(ctx, s, gone)
				topicAttributes(ctx, s, "not-an-arn")
				topicAttributes(ctx, s, "arn:aws:sns:us-east-1:000000000000")
				_, _ = call(ctx, s, "GetTopicAttributes", &sns.GetTopicAttributesInput{}, s.side.sns.GetTopicAttributes)
				deleteTopic(ctx, s, "not-an-arn")
			},
		},
		{
			Name: "sns/topic/list",
			Body: func(ctx context.Context, s *Session) {
				create := inRegion(regionListTopics, s.side.sns.CreateTopic)
				list := inRegion(regionListTopics, s.side.sns.ListTopics)

				_, _ = call(ctx, s, "ListTopics", &sns.ListTopicsInput{}, list)

				for _, n := range []string{"t-list-b", "t-list-a", "t-list-c.fifo"} {
					in := &sns.CreateTopicInput{Name: aws.String(n)}
					if strings.HasSuffix(n, ".fifo") {
						in.Attributes = map[string]string{"FifoTopic": "true"}
					}

					_, _ = call(ctx, s, "CreateTopic", in, create)
				}

				_, _ = call(ctx, s, "ListTopics", &sns.ListTopicsInput{}, list)
				_, _ = call(ctx, s, "ListTopics", &sns.ListTopicsInput{NextToken: aws.String("bogus")}, list)
			},
			Teardown: func(ctx context.Context, s *Session) {
				del := inRegion(regionListTopics, s.side.sns.DeleteTopic)
				for _, n := range []string{"t-list-b", "t-list-a", "t-list-c.fifo"} {
					_, _ = call(ctx, s, "DeleteTopic",
						&sns.DeleteTopicInput{TopicArn: aws.String(topicARN(regionListTopics, n))}, del)
				}
			},
		},
		topicCase("sns/topic/tags", nil, func(ctx context.Context, s *Session, arn string) {
			tagIn := func(arn string, ts []types.Tag) {
				_, _ = call(ctx, s, "TagResource", &sns.TagResourceInput{ResourceArn: aws.String(arn), Tags: ts},
					s.side.sns.TagResource)
			}
			list := func(arn string) {
				_, _ = call(ctx, s, "ListTagsForResource", &sns.ListTagsForResourceInput{ResourceArn: aws.String(arn)},
					s.side.sns.ListTagsForResource)
			}
			untag := func(arn string, keys ...string) {
				_, _ = call(ctx, s, "UntagResource", &sns.UntagResourceInput{ResourceArn: aws.String(arn), TagKeys: keys},
					s.side.sns.UntagResource)
			}

			list(arn)
			tagIn(arn, []types.Tag{tag("b", "2"), tag("a", "1"), tag("c", "")})
			list(arn)
			tagIn(arn, []types.Tag{tag("a", "changed")})
			untag(arn, "b", "absent")
			list(arn)
			tagIn(arn, tags(50))
			tagIn(arn, []types.Tag{tag("a", "x"), tag("a", "y")})
			tagIn(arn, []types.Tag{tag(strings.Repeat("k", 129), "v")})
			tagIn(arn, []types.Tag{tag("k", strings.Repeat("v", 257))})
			tagIn(arn, []types.Tag{{Key: aws.String("nil-value")}})
			tagIn(arn, nil)
			untag(arn)
			list(arn)

			gone := topicARN(region, "t-tags-missing")
			tagIn(gone, []types.Tag{tag("a", "1")})
			list(gone)
			untag(gone, "a")
			list("not-an-arn")
		}),
		{
			Name: "sns/topic/create-with-tags",
			Body: func(ctx context.Context, s *Session) {
				name := "t-create-with-tags"
				createTopic(ctx, s, &sns.CreateTopicInput{Name: aws.String(name), Tags: []types.Tag{tag("a", "1")}})
				_, _ = call(ctx, s, "ListTagsForResource",
					&sns.ListTagsForResourceInput{ResourceArn: aws.String(topicARN(region, name))},
					s.side.sns.ListTagsForResource)
				createTopic(ctx, s, &sns.CreateTopicInput{Name: aws.String(name), Tags: []types.Tag{tag("a", "2")}})
				createTopic(ctx, s, &sns.CreateTopicInput{Name: aws.String("t-create-many-tags"), Tags: tags(51)})
			},
			Teardown: func(ctx context.Context, s *Session) {
				deleteTopic(ctx, s, topicARN(region, "t-create-with-tags"))
				deleteTopic(ctx, s, topicARN(region, "t-create-many-tags"))
			},
		},
		topicCase("sns/topic/permissions", nil, func(ctx context.Context, s *Session, arn string) {
			add := func(in *sns.AddPermissionInput) {
				_, _ = call(ctx, s, "AddPermission", in, s.side.sns.AddPermission)
			}
			remove := func(label string) {
				_, _ = call(ctx, s, "RemovePermission",
					&sns.RemovePermissionInput{TopicArn: aws.String(arn), Label: aws.String(label)},
					s.side.sns.RemovePermission)
			}

			add(&sns.AddPermissionInput{
				TopicArn: aws.String(arn), Label: aws.String("one"),
				AWSAccountId: []string{"111111111111"}, ActionName: []string{"Publish"},
			})
			topicAttributes(ctx, s, arn)
			add(&sns.AddPermissionInput{
				TopicArn: aws.String(arn), Label: aws.String("one"),
				AWSAccountId: []string{"222222222222"}, ActionName: []string{"Subscribe"},
			})
			add(&sns.AddPermissionInput{TopicArn: aws.String(arn), Label: aws.String("empty")})
			remove("one")
			remove("one")
			topicAttributes(ctx, s, arn)
			add(&sns.AddPermissionInput{
				TopicArn: aws.String(topicARN(region, "t-perm-missing")), Label: aws.String("x"),
				AWSAccountId: []string{"111111111111"}, ActionName: []string{"Publish"},
			})
		}),
	}
}
