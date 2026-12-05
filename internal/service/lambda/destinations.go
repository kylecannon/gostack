package lambda

import (
	"context"
	"fmt"
	"net/http"
	"net/url"

	"github.com/kylecannon/gostack/internal/inproc"
)

// The services a destination names, by the service of its ARN.
const (
	destinationSQS    = "sqs"
	destinationSNS    = "sns"
	destinationS3     = "s3"
	destinationLambda = "lambda"

	snsService     = "sns"
	snsVersion     = "2010-03-31"
	formType       = "application/x-www-form-urlencoded; charset=utf-8"
	s3Service      = "s3"
	arnServicePart = 2
	arnRegionPart  = 3
	arnAccountPart = 4
	arnNamePart    = 5
	// functionsPath is where Lambda's function operations live.
	functionsPath = "/2015-03-31/functions"
)

// sendToQueue sends body to the queue arn names, with attributes when not
// nil.
func (p *Provider) sendToQueue(ctx context.Context, arn, body string, attributes map[string]any) error {
	in := map[string]any{fieldQueueURL: queueURL(arn), "MessageBody": body}
	if attributes != nil {
		in["MessageAttributes"] = attributes
	}

	return p.do(ctx, arn, sqsService, sqsTargetPrefix+"SendMessage", in, nil, nil)
}

// publishToTopic publishes body to the topic arn names.
func (p *Provider) publishToTopic(ctx context.Context, arn, body string) error {
	form := url.Values{
		"Action": {"Publish"}, "Version": {snsVersion}, "TopicArn": {arn}, "Message": {body},
	}

	resp, err := p.client.Do(ctx, inproc.Call{
		Account: arnPart(arn, arnAccountPart), Region: arnPart(arn, arnRegionPart), Service: snsService,
		ContentType: formType, Body: []byte(form.Encode()),
	})
	if err != nil {
		return fmt.Errorf("publish to %s: %w", arn, err)
	}

	if !resp.OK() {
		return fmt.Errorf("publish to %s: status %d: %s", arn, resp.Status, resp.Body)
	}

	return nil
}

// invokeAsync invokes the function fnARN names with payload, as an Event
// invocation the account makes in region.
func (p *Provider) invokeAsync(ctx context.Context, accountID, region, fnARN string, payload []byte) error {
	resp, err := p.client.Do(ctx, inproc.Call{
		Account: accountID, Region: region, Service: serviceName, Method: http.MethodPost,
		Path: functionsPath + "/" + fnARN + "/invocations", Body: payload,
		Header: http.Header{"X-Amz-Invocation-Type": {invokeEvent}},
	})
	if err != nil {
		return fmt.Errorf("invoke %s: %w", fnARN, err)
	}

	if !resp.OK() {
		return fmt.Errorf("invoke %s: status %d: %s", fnARN, resp.Status, resp.Body)
	}

	return nil
}

// putObject writes body to key in the bucket arn names, as the account the
// mapping is in: a bucket's ARN names none.
func (p *Provider) putObject(ctx context.Context, accountID, region, arn, key string, body []byte) error {
	resp, err := p.client.Do(ctx, inproc.Call{
		Account: accountID, Region: region, Service: s3Service, Method: http.MethodPut,
		Path: "/" + arnPart(arn, arnNamePart) + "/" + key, Body: body,
	})
	if err != nil {
		return fmt.Errorf("put to %s: %w", arn, err)
	}

	if !resp.OK() {
		return fmt.Errorf("put to %s: status %d: %s", arn, resp.Status, resp.Body)
	}

	return nil
}
