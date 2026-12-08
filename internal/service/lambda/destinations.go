package lambda

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"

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

// attribute is a message attribute: its name, its data type and its value.
type attribute struct {
	name, dataType, value string
}

// sendToQueue sends body to the queue arn names, with attributes.
func (p *Provider) sendToQueue(ctx context.Context, arn, body string, attributes []attribute) error {
	in := map[string]any{fieldQueueURL: queueURL(arn), "MessageBody": body}
	if len(attributes) > 0 {
		values := make(map[string]any, len(attributes))
		for _, a := range attributes {
			values[a.name] = map[string]any{"DataType": a.dataType, "StringValue": a.value}
		}

		in["MessageAttributes"] = values
	}

	return p.do(ctx, arn, sqsService, sqsTargetPrefix+"SendMessage", in, nil, nil)
}

// publishToTopic publishes body to the topic arn names, with attributes.
func (p *Provider) publishToTopic(ctx context.Context, arn, body string, attributes []attribute) error {
	form := url.Values{
		"Action": {"Publish"}, "Version": {snsVersion}, "TopicArn": {arn}, "Message": {body},
	}

	for i, a := range attributes {
		entry := "MessageAttributes.entry." + strconv.Itoa(i+1) + "."
		form.Set(entry+"Name", a.name)
		form.Set(entry+"Value.DataType", a.dataType)
		form.Set(entry+"Value.StringValue", a.value)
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

// invokeEventOf invokes the function fnARN names with payload, as an Event
// invocation the account makes in region.
func (p *Provider) invokeEventOf(ctx context.Context, accountID, region, fnARN string, payload []byte) error {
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
