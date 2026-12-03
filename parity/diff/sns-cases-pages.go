package main

import (
	"context"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
)

// regionPages is the region of the pagination case, which lists all of it.
const regionPages = "ap-northeast-1"

// pageSize is the most items one page of ListTopics, ListSubscriptions or
// ListSubscriptionsByTopic holds; pagesOf makes one page and a few more.
const (
	pageSize = 100
	pagesOf  = pageSize + 5
)

// snsPageCases cover pagination: each list over more than one page, followed
// by its NextToken to the end.
func snsPageCases() []*Case {
	return []*Case{pagesCase()}
}

// pagesCase creates pagesOf topics and pagesOf subscriptions to one of them
// in a region of its own, then follows each list's pages.
func pagesCase() *Case {
	topics := make([]string, pagesOf)
	for i := range topics {
		topics[i] = "t-pages-" + strconv.Itoa(i)
	}

	return &Case{
		Name: "sns/pages",
		Body: func(ctx context.Context, s *Session) {
			client := s.side.sns()
			create := inRegion(regionPages, client.CreateTopic)
			sub := inRegion(regionPages, client.Subscribe)
			arn := topicARN(regionPages, topics[0])

			for _, t := range topics {
				_, _ = call(ctx, s, "CreateTopic", &sns.CreateTopicInput{Name: aws.String(t)}, create)
			}

			subs := make([]*string, 0, pagesOf)

			for i := range pagesOf {
				out, _ := call(ctx, s, "Subscribe", &sns.SubscribeInput{
					TopicArn: aws.String(arn), Protocol: aws.String(protoSQS),
					Endpoint: aws.String("arn:aws:sqs:" + regionPages + ":" + account + ":q-pages-" + strconv.Itoa(i)),
				}, sub)
				if out != nil {
					subs = append(subs, out.SubscriptionArn)
				}
			}

			listPages(ctx, s, arn)

			for _, a := range subs {
				_, _ = call(ctx, s, "Unsubscribe", &sns.UnsubscribeInput{SubscriptionArn: a},
					inRegion(regionPages, client.Unsubscribe))
			}

			for _, t := range topics {
				_, _ = call(ctx, s, "DeleteTopic", &sns.DeleteTopicInput{TopicArn: aws.String(topicARN(regionPages, t))},
					inRegion(regionPages, client.DeleteTopic))
			}
		},
	}
}

// listPages follows the pages of ListTopics, ListSubscriptions and the
// ListSubscriptionsByTopic of the topic arn, in regionPages.
func listPages(ctx context.Context, s *Session, arn string) {
	client := s.side.sns()

	pages(func(token *string) *string {
		out, _ := call(ctx, s, "ListTopics", &sns.ListTopicsInput{NextToken: token},
			inRegion(regionPages, client.ListTopics))
		if out == nil {
			return nil
		}

		return out.NextToken
	})
	pages(func(token *string) *string {
		out, _ := call(ctx, s, "ListSubscriptions", &sns.ListSubscriptionsInput{NextToken: token},
			inRegion(regionPages, client.ListSubscriptions))
		if out == nil {
			return nil
		}

		return out.NextToken
	})
	pages(func(token *string) *string {
		out, _ := call(ctx, s, "ListSubscriptionsByTopic",
			&sns.ListSubscriptionsByTopicInput{TopicArn: aws.String(arn), NextToken: token},
			inRegion(regionPages, client.ListSubscriptionsByTopic))
		if out == nil {
			return nil
		}

		return out.NextToken
	})
}

// pages calls list from the first page, then with each NextToken it
// answers, until one answers none. It stops after a few more pages than the
// case made, so a server that answers a token forever does not hold the run.
func pages(list func(token *string) *string) {
	var token *string

	for range pagesOf/pageSize + 2 {
		token = list(token)
		if aws.ToString(token) == "" {
			return
		}
	}
}
