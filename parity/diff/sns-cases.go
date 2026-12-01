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
// ListTopics, tags and permissions.
func snsTopicCases() []*Case {
	return []*Case{
		topicAttributesCase(), topicCreateAgainCase(), topicFifoCase(), topicNamesCase(), topicMissingCase(),
		topicListCase(), topicTagsCase(), topicCreateWithTagsCase(), topicPermissionsCase(),
	}
}

func topicAttributesCase() *Case {
	return topicCase("sns/topic/attributes", map[string]string{attrDisplayName: "d"},
		func(ctx context.Context, s *Session, arn string) {
			topicAttributes(ctx, s, arn)

			for _, kv := range [][2]string{
				{attrDisplayName, "shown"},
				{"DeliveryPolicy", `{"http":{"defaultHealthyRetryPolicy":{"numRetries":5}}}`},
				{"KmsMasterKeyId", "alias/aws/sns"},
				{"SignatureVersion", "2"},
				{"TracingConfig", "Active"},
				{"Policy", `{"Version":"2012-10-17","Statement":[]}`},
				{attrContentDedup, valTrue},
				{attrFifoTopic, valTrue},
				{"NoSuchAttribute", "x"},
				{"SignatureVersion", "3"},
			} {
				setTopicAttribute(ctx, s, arn, kv[0], aws.String(kv[1]))
			}

			setTopicAttribute(ctx, s, arn, attrDisplayName, nil)
			topicAttributes(ctx, s, arn)
		})
}

func topicCreateAgainCase() *Case {
	return topicCase("sns/topic/create-again", map[string]string{attrDisplayName: "d"},
		func(ctx context.Context, s *Session, arn string) {
			name := arn[strings.LastIndex(arn, ":")+1:]
			createTopic(ctx, s, &sns.CreateTopicInput{Name: aws.String(name)})
			createTopic(ctx, s, &sns.CreateTopicInput{
				Name: aws.String(name), Attributes: map[string]string{attrDisplayName: "d"},
			})
			createTopic(ctx, s, &sns.CreateTopicInput{
				Name: aws.String(name), Attributes: map[string]string{attrDisplayName: "other"},
			})
			createTopic(ctx, s, &sns.CreateTopicInput{Name: aws.String(name), Tags: []types.Tag{tag("a", "1")}})
			topicAttributes(ctx, s, arn)
		})
}

func topicFifoCase() *Case {
	return topicCase("sns/topic/fifo", map[string]string{attrFifoTopic: valTrue, attrContentDedup: valTrue},
		func(ctx context.Context, s *Session, arn string) {
			topicAttributes(ctx, s, arn)
			setTopicAttribute(ctx, s, arn, attrContentDedup, aws.String(valFalse))
			setTopicAttribute(ctx, s, arn, attrFifoTopic, aws.String(valFalse))
			topicAttributes(ctx, s, arn)
		})
}

func topicNamesCase() *Case {
	return &Case{
		Name: "sns/topic/names",
		Body: func(ctx context.Context, s *Session) {
			for _, in := range []*sns.CreateTopicInput{
				{},
				{Name: aws.String("")},
				{Name: aws.String("has space")},
				{Name: aws.String("has.dot")},
				{Name: aws.String(strings.Repeat("n", topicNameMax+1))},
				{Name: aws.String("t-names-nofifo.fifo")},
				{Name: aws.String("t-names-fifoattr"), Attributes: map[string]string{attrFifoTopic: valTrue}},
				{Name: aws.String("t-names-false.fifo"), Attributes: map[string]string{attrFifoTopic: valFalse}},
				{Name: aws.String("t-names-std"), Attributes: map[string]string{attrContentDedup: valTrue}},
				{Name: aws.String("t-names-bad"), Attributes: map[string]string{attrUnknown: "1"}},
			} {
				createTopic(ctx, s, in)
			}

			long := strings.Repeat("n", topicNameMax)
			createTopic(ctx, s, &sns.CreateTopicInput{Name: aws.String(long)})
			deleteTopic(ctx, s, topicARN(region, long))
		},
		Teardown: func(ctx context.Context, s *Session) {
			deleteTopic(ctx, s, topicARN(region, "t-names-nofifo.fifo"))
			deleteTopic(ctx, s, topicARN(region, "t-names-false.fifo"))
			deleteTopic(ctx, s, topicARN(region, "t-names-std"))
		},
	}
}

func topicMissingCase() *Case {
	return &Case{
		Name: "sns/topic/missing",
		Body: func(ctx context.Context, s *Session) {
			gone := topicARN(region, "t-missing")
			topicAttributes(ctx, s, gone)
			setTopicAttribute(ctx, s, gone, attrDisplayName, aws.String("x"))
			deleteTopic(ctx, s, gone)
			topicAttributes(ctx, s, "not-an-arn")
			topicAttributes(ctx, s, "arn:aws:sns:us-east-1:000000000000")
			_, _ = call(ctx, s, "GetTopicAttributes", &sns.GetTopicAttributesInput{}, s.side.sns().GetTopicAttributes)
			deleteTopic(ctx, s, "not-an-arn")
		},
	}
}

func topicListCase() *Case {
	names := []string{"t-list-b", "t-list-a", "t-list-c.fifo"}

	return &Case{
		Name: "sns/topic/list",
		Body: func(ctx context.Context, s *Session) {
			create := inRegion(regionListTopics, s.side.sns().CreateTopic)
			list := inRegion(regionListTopics, s.side.sns().ListTopics)

			_, _ = call(ctx, s, "ListTopics", &sns.ListTopicsInput{}, list)

			for _, n := range names {
				in := &sns.CreateTopicInput{Name: aws.String(n)}
				if strings.HasSuffix(n, ".fifo") {
					in.Attributes = map[string]string{attrFifoTopic: valTrue}
				}

				_, _ = call(ctx, s, "CreateTopic", in, create)
			}

			_, _ = call(ctx, s, "ListTopics", &sns.ListTopicsInput{}, list)
			_, _ = call(ctx, s, "ListTopics", &sns.ListTopicsInput{NextToken: aws.String("bogus")}, list)
		},
		Teardown: func(ctx context.Context, s *Session) {
			del := inRegion(regionListTopics, s.side.sns().DeleteTopic)
			for _, n := range names {
				_, _ = call(ctx, s, "DeleteTopic",
					&sns.DeleteTopicInput{TopicArn: aws.String(topicARN(regionListTopics, n))}, del)
			}
		},
	}
}

func topicTagsCase() *Case {
	return topicCase("sns/topic/tags", nil, func(ctx context.Context, s *Session, arn string) {
		listTags(ctx, s, arn)
		tagResource(ctx, s, arn, []types.Tag{tag("b", "2"), tag("a", "1"), tag("c", "")})
		listTags(ctx, s, arn)
		tagResource(ctx, s, arn, []types.Tag{tag("a", "changed")})
		untagResource(ctx, s, arn, "b", "absent")
		listTags(ctx, s, arn)
		tagResource(ctx, s, arn, tags(tagsMax))
		tagResource(ctx, s, arn, []types.Tag{tag("a", "x"), tag("a", "y")})
		tagResource(ctx, s, arn, []types.Tag{tag(strings.Repeat("k", tagKeyMax+1), "v")})
		tagResource(ctx, s, arn, []types.Tag{tag("k", strings.Repeat("v", tagValueMax+1))})
		tagResource(ctx, s, arn, []types.Tag{{Key: aws.String("nil-value")}})
		tagResource(ctx, s, arn, nil)
		untagResource(ctx, s, arn)
		listTags(ctx, s, arn)

		gone := topicARN(region, "t-tags-missing")
		tagResource(ctx, s, gone, []types.Tag{tag("a", "1")})
		listTags(ctx, s, gone)
		untagResource(ctx, s, gone, "a")
		listTags(ctx, s, "not-an-arn")
	})
}

func topicCreateWithTagsCase() *Case {
	const name, many = "t-create-with-tags", "t-create-many-tags"

	return &Case{
		Name: "sns/topic/create-with-tags",
		Body: func(ctx context.Context, s *Session) {
			createTopic(ctx, s, &sns.CreateTopicInput{Name: aws.String(name), Tags: []types.Tag{tag("a", "1")}})
			listTags(ctx, s, topicARN(region, name))
			createTopic(ctx, s, &sns.CreateTopicInput{Name: aws.String(name), Tags: []types.Tag{tag("a", "2")}})
			createTopic(ctx, s, &sns.CreateTopicInput{Name: aws.String(many), Tags: tags(tagsMax + 1)})
		},
		Teardown: func(ctx context.Context, s *Session) {
			deleteTopic(ctx, s, topicARN(region, name))
			deleteTopic(ctx, s, topicARN(region, many))
		},
	}
}

func topicPermissionsCase() *Case {
	return topicCase("sns/topic/permissions", nil, func(ctx context.Context, s *Session, arn string) {
		add := func(in *sns.AddPermissionInput) {
			_, _ = call(ctx, s, "AddPermission", in, s.side.sns().AddPermission)
		}
		remove := func(label string) {
			_, _ = call(ctx, s, "RemovePermission",
				&sns.RemovePermissionInput{TopicArn: aws.String(arn), Label: aws.String(label)},
				s.side.sns().RemovePermission)
		}

		add(&sns.AddPermissionInput{
			TopicArn: aws.String(arn), Label: aws.String("one"),
			AWSAccountId: []string{"111111111111"}, ActionName: []string{opPublish},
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
			AWSAccountId: []string{"111111111111"}, ActionName: []string{opPublish},
		})
	})
}
