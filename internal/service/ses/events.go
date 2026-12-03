package ses

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	api "github.com/kylecannon/gostack/internal/api/ses"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/protocol/awsjson"
)

const (
	snsService     = "sns"
	snsVersion     = "2010-03-31"
	snsContentType = "application/x-www-form-urlencoded"
	arnFieldCount  = 6

	eventSend     = "send"
	eventDelivery = "delivery"

	// validationMessage is what LocalStack publishes to a topic when an event
	// destination names it.
	validationMessage = "Successfully validated SNS topic for Amazon SES event publishing."
	// eventSubject is the Subject of every event SES publishes.
	eventSubject = "Amazon SES Email Event Notification"

	// eventTimeLayout is Python's datetime.isoformat for a UTC time with
	// microseconds, which LocalStack's events carry.
	eventTimeLayout = "2006-01-02T15:04:05.000000-07:00"
)

var (
	errTopicARN = errors.New("not a topic ARN")
	errPublish  = errors.New("sns publish refused")
)

// topicCall is the query call of an SNS action, made as the account that owns
// the topic in the region its ARN names, as LocalStack's _client_for_topic
// does.
func topicCall(arn, action string, params url.Values) (inproc.Call, error) {
	fields := strings.SplitN(arn, ":", arnFieldCount)
	if len(fields) < arnFieldCount {
		return inproc.Call{}, errTopicARN
	}

	form := url.Values{"Action": {action}, "Version": {snsVersion}, "TopicArn": {arn}}
	maps.Copy(form, params)

	return inproc.Call{
		Account: fields[4], Region: fields[3], Service: snsService, ContentType: snsContentType,
		Body: []byte(form.Encode()),
	}, nil
}

// validateTopic checks that the topic an event destination names exists and
// publishes LocalStack's validation message to it. A gateway that does not
// serve SNS leaves the topic unchecked.
func (p *Provider) validateTopic(ctx context.Context, arn string) error {
	missing := api.NewInvalidSNSDestinationException("SNS topic <" + arn + "> not found.")

	attrs, err := topicCall(arn, "GetTopicAttributes", nil)
	if err != nil {
		return missing
	}

	resp, err := p.client.Do(ctx, attrs)

	switch {
	case errors.Is(err, inproc.ErrNotBound), err == nil && resp.NotEnabled():
		return nil
	case err != nil:
		return awserr.Internal("check the SNS topic: " + err.Error())
	case !resp.OK():
		return missing
	}

	return p.publish(ctx, arn, validationMessage, "")
}

// publish sends message to the topic arn, with subject unless it is "".
func (p *Provider) publish(ctx context.Context, arn, message, subject string) error {
	params := url.Values{"Message": {message}}
	if subject != "" {
		params.Set("Subject", subject)
	}

	c, err := topicCall(arn, "Publish", params)
	if err != nil {
		return err
	}

	resp, err := p.client.Do(ctx, c)

	switch {
	case errors.Is(err, inproc.ErrNotBound), err == nil && resp.NotEnabled():
		return nil
	case err != nil:
		return fmt.Errorf("%w: %w", errPublish, err)
	case !resp.OK():
		return fmt.Errorf("%w: status %d", errPublish, resp.Status)
	}

	return nil
}

// sendEvent is what the events of one send say: LocalStack's
// EventDestinationPayload, with the place of the call.
type sendEvent struct {
	account, region, partition string

	messageID  string
	source     string
	recipients []string
	tags       []api.MessageTag
	// templated leaves sourceArn out of the Send event, as LocalStack's does
	// for SendTemplatedEmail.
	templated bool
}

// notify publishes the events of a send to the SNS destinations that match
// them: to each enabled one, a Send event when it matches "send", then a
// Delivery event when it matches "delivery", once each whatever the order or
// repeats of its MatchingEventTypes, as LocalStack's notify_event_destinations
// does. A publish that fails is logged and
// dropped, as in LocalStack, so a topic deleted after its destination was made
// loses the events and the send still succeeds. The caller holds no SES lock.
func (p *Provider) notify(ctx context.Context, destinations []api.EventDestination, ev *sendEvent) {
	var now time.Time

	for _, d := range destinations {
		if !isTrue(d.Enabled) || d.SNSDestination == nil || deref(d.SNSDestination.TopicARN) == "" {
			continue
		}

		if now.IsZero() {
			now = p.now().UTC()
		}

		arn := deref(d.SNSDestination.TopicARN)

		for _, kind := range [...]string{eventSend, eventDelivery} {
			if !slices.Contains(d.MatchingEventTypes, kind) {
				continue
			}

			body := ev.appendSend(nil, now)
			if kind == eventDelivery {
				body = ev.appendDelivery(nil, now)
			}

			err := p.publish(ctx, arn, string(body), eventSubject)
			if err != nil {
				slog.Warn("ses: publish event", "topic", arn, "error", err)
			}
		}
	}
}

// appendSend appends the Send event, its keys in LocalStack's order:
// sourceArn, when there is one, comes last in mail.
func (ev *sendEvent) appendSend(b []byte, now time.Time) []byte {
	b = append(b, `{"eventType":"Send","mail":{`...)
	b = ev.appendMailHead(b, now, "")

	if !ev.templated {
		b = append(b, `,"sourceArn":`...)
		b = awsjson.AppendQuote(b, ev.sourceARN())
	}

	return append(b, `},"send":{}}`...)
}

// appendDelivery appends the Delivery event, its keys in LocalStack's order.
func (ev *sendEvent) appendDelivery(b []byte, now time.Time) []byte {
	b = append(b, `{"eventType":"Delivery","mail":{`...)
	b = ev.appendMailHead(b, now, ev.sourceARN())
	b = append(b, `},"delivery":{"recipients":`...)
	b = appendStrings(b, ev.recipients)
	b = append(b, `,"timestamp":`...)
	b = awsjson.AppendQuote(b, now.Format(eventTimeLayout))

	return append(b, "}}"...)
}

// appendMailHead appends the members of mail: timestamp, source, sourceArn
// when sourceARN is not "", sendingAccountId, destination, messageId and tags.
func (ev *sendEvent) appendMailHead(b []byte, now time.Time, sourceARN string) []byte {
	b = append(b, `"timestamp":`...)
	b = awsjson.AppendQuote(b, now.Format(eventTimeLayout))
	b = append(b, `,"source":`...)
	b = awsjson.AppendQuote(b, ev.source)

	if sourceARN != "" {
		b = append(b, `,"sourceArn":`...)
		b = awsjson.AppendQuote(b, sourceARN)
	}

	b = append(b, `,"sendingAccountId":`...)
	b = awsjson.AppendQuote(b, ev.account)
	b = append(b, `,"destination":`...)
	b = appendStrings(b, ev.recipients)
	b = append(b, `,"messageId":`...)
	b = awsjson.AppendQuote(b, ev.messageID)
	b = append(b, `,"tags":{`...)

	// Each tag name once, in the order it first appears, with every value
	// given for it.
	var names []string

	values := map[string][]string{}

	for _, t := range ev.tags {
		name := deref(t.Name)
		if _, ok := values[name]; !ok {
			names = append(names, name)
		}

		values[name] = append(values[name], deref(t.Value))
	}

	for i, name := range names {
		if i > 0 {
			b = append(b, ',')
		}

		b = awsjson.AppendQuote(b, name)
		b = append(b, ':')
		b = appendStrings(b, values[name])
	}

	return append(b, '}')
}

// sourceARN is the ARN of the sending identity.
func (ev *sendEvent) sourceARN() string {
	return "arn:" + ev.partition + ":ses:" + ev.region + ":" + ev.account + ":identity/" + ev.source
}

// appendStrings appends ss as a JSON array of strings.
func appendStrings(b []byte, ss []string) []byte {
	b = append(b, '[')

	for i, s := range ss {
		if i > 0 {
			b = append(b, ',')
		}

		b = awsjson.AppendQuote(b, s)
	}

	return append(b, ']')
}
