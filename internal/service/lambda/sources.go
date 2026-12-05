package lambda

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/kylecannon/gostack/internal/inproc"
)

// The json protocols of the services a mapping reads and a destination
// writes to.
const (
	sqsService       = "sqs"
	sqsTargetPrefix  = "AmazonSQS."
	streamsService   = "dynamodb"
	streamsTarget    = "DynamoDBStreams_20120810."
	jsonContentType  = "application/x-amz-json-1.0"
	sqsMessageHeader = "X-Localstack-Sqs-Override-Message-Count"
	sqsWaitHeader    = "X-Localstack-Sqs-Override-Wait-Time-Seconds"
	fieldQueueURL    = "QueueUrl"
	fieldStreamARN   = "StreamArn"
	// queueHost is the host of the queue URLs Lambda builds; SQS reads the
	// region from its first label and the account and name from the path.
	queueHost = "localhost.localstack.cloud:4566"
)

// callError is an error a service answered a call with: its code, as boto3
// would report it, and its message.
type callError struct {
	status        int
	code, message string
}

func (e *callError) Error() string {
	return e.code + ": " + e.message
}

// errorBody is a json protocol error.
type errorBody struct {
	Type         string `json:"__type"`
	Message      string `json:"message"`
	MessageUpper string `json:"Message"`
}

// arnPart is the part i of an ARN, empty when it has none.
func arnPart(arn string, i int) string {
	parts := strings.SplitN(arn, ":", arnParts)
	if len(parts) <= i {
		return ""
	}

	return parts[i]
}

// do makes a json call as the account and in the region the ARN names, and
// decodes its answer into out, which may be nil. A call the service refused
// is a *callError.
func (p *Provider) do(ctx context.Context, arn, service, target string, in, out any, header http.Header) error {
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("encode %s: %w", target, err)
	}

	resp, err := p.client.Do(ctx, inproc.Call{
		Account: arnPart(arn, 4), Region: arnPart(arn, 3), Service: service, Target: target, //nolint:mnd // ARN parts
		ContentType: jsonContentType, Body: body, Header: header,
	})
	if err != nil {
		return fmt.Errorf("%s: %w", target, err)
	}

	if !resp.OK() {
		return answerError(resp)
	}

	if out == nil || len(resp.Body) == 0 {
		return nil
	}

	err = json.Unmarshal(resp.Body, out)
	if err != nil {
		return fmt.Errorf("decode %s: %w", target, err)
	}

	return nil
}

// answerError reads the error of a json answer as boto3 does: the code of a
// query-compatible service from x-amzn-query-error, else __type without its
// namespace.
func answerError(resp inproc.Response) error {
	var eb errorBody

	_ = json.Unmarshal(resp.Body, &eb)

	code := eb.Type
	if i := strings.LastIndexByte(code, '#'); i >= 0 {
		code = code[i+1:]
	}

	if q := resp.Header.Get("X-Amzn-Query-Error"); q != "" {
		code, _, _ = strings.Cut(q, ";")
	}

	msg := eb.Message
	if msg == "" {
		msg = eb.MessageUpper
	}

	return &callError{status: resp.Status, code: code, message: msg}
}

// queueURL is a URL SQS reads the queue an ARN names from.
func queueURL(arn string) string {
	u := url.URL{
		Scheme: "http", Host: "sqs." + arnPart(arn, 3) + "." + queueHost, //nolint:mnd // ARN parts
		Path: "/" + arnPart(arn, 4) + "/" + arnPart(arn, 5), //nolint:mnd // ARN parts
	}

	return u.String()
}

// checkSource checks that the source of a mapping exists, as LocalStack's
// check_service_resource_exists does: a queue with GetQueueAttributes, a
// DynamoDB stream with DescribeStream. A Kinesis stream is not checked, as
// gostack has no Kinesis.
func (p *Provider) checkSource(ctx context.Context, _ call, arn string) error {
	switch sourceService(arn) {
	case sourceSQS:
		err := p.do(ctx, arn, sqsService, sqsTargetPrefix+"GetQueueAttributes",
			map[string]any{fieldQueueURL: queueURL(arn)}, nil, nil)

		ce, ok := errors.AsType[*callError](err)
		if ok && ce.code == "AWS.SimpleQueueService.NonExistentQueue" {
			return invalidParameter("Error occurred while ReceiveMessage. SQS Error Code: " + ce.code +
				". SQS Error Message: " + ce.message)
		}

		return wrapSourceError(err)
	case sourceDynamoDB:
		err := p.do(ctx, arn, streamsService, streamsTarget+"DescribeStream",
			map[string]any{fieldStreamARN: arn}, nil, nil)

		ce, ok := errors.AsType[*callError](err)
		if ok && ce.code == "ResourceNotFoundException" {
			return invalidParameter("Stream not found: " + arn)
		}

		return wrapSourceError(err)
	default:
		return nil
	}
}

// wrapSourceError is the answer for a source check that failed otherwise.
func wrapSourceError(err error) error {
	if err == nil {
		return nil
	}

	return serviceError("Internal error while checking the event source: " + err.Error())
}

// sourceOf is the source the poller of m reads, nil for one gostack cannot
// read.
func (p *Provider) sourceOf(accountID, region string, m *mapping) source { //nolint:ireturn // one of two sources
	cfg := m.out()

	var filters []*compiledFilter

	if cfg.FilterCriteria != nil {
		for _, f := range cfg.FilterCriteria.Filters {
			if pat := compileFilter(str(f.Pattern)); pat != nil {
				filters = append(filters, pat)
			}
		}
	}

	target := &mappingTarget{
		p: p, account: accountID, region: region, functionARN: str(cfg.FunctionArn),
		reportFailures: len(cfg.FunctionResponseTypes) == 1 && cfg.FunctionResponseTypes[0] == "ReportBatchItemFailures",
	}

	switch sourceService(str(cfg.EventSourceArn)) {
	case sourceSQS:
		return newQueueSource(p, cfg, filters, target)
	case sourceDynamoDB:
		return newStreamSource(p, cfg, filters, target)
	default:
		return nil
	}
}

// itoa is the decimal form of n.
func itoa(n int32) string {
	return strconv.Itoa(int(n))
}
