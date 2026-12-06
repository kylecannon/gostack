package stepfunctions

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strings"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/inproc"
)

// CloudWatch Logs as the logging check calls it.
const (
	logsService     = "logs"
	logsTarget      = "Logs_20140328.CreateLogStream"
	logsContentType = "application/x-amz-json-1.1"
	// validationStream is the stream AWS creates in a log group to check that
	// it can deliver to it.
	validationStream = "log_stream_created_by_aws_to_validate_log_delivery_subscriptions"
)

var (
	errOneDestination = sfnapi.NewInvalidLoggingConfiguration(
		"Invalid Logging Configuration: Must specify exactly one Log Destination.")
	errNoDestination = sfnapi.NewInvalidLoggingConfiguration(
		"Invalid Logging Configuration: Log Destination not found.")
)

// loggingOf checks a request's logging configuration and returns it with its
// defaults: level OFF and no execution data. A nil configuration is the
// default one.
func loggingOf(in *sfnapi.LoggingConfiguration) (logging, error) {
	l := logging{Level: logOff}
	if in == nil {
		return l, nil
	}

	if len(in.Destinations) > 1 {
		return logging{}, errOneDestination
	}

	if in.Level != nil && *in.Level != logOff && len(in.Destinations) == 0 {
		return logging{}, errOneDestination
	}

	if in.Level != nil {
		l.Level = *in.Level
	}

	if in.IncludeExecutionData != nil {
		l.IncludeExecutionData = *in.IncludeExecutionData
	}

	if in.Destinations != nil {
		l.Destinations = make([]string, 0, len(in.Destinations))
		for _, d := range in.Destinations {
			arn := ""
			if d.CloudWatchLogsLogGroup != nil {
				arn = deref(d.CloudWatchLogsLogGroup.LogGroupArn)
			}

			l.Destinations = append(l.Destinations, arn)
		}
	}

	return l, nil
}

// output is the configuration as DescribeStateMachine answers it.
func (l *logging) output() *sfnapi.LoggingConfiguration {
	out := &sfnapi.LoggingConfiguration{Level: new(l.Level), IncludeExecutionData: new(l.IncludeExecutionData)}

	if l.Destinations != nil {
		out.Destinations = make([]sfnapi.LogDestination, 0, len(l.Destinations))
		for _, arn := range l.Destinations {
			group := &sfnapi.CloudWatchLogsLogGroup{}
			if arn != "" {
				group.LogGroupArn = new(arn)
			}

			out.Destinations = append(out.Destinations, sfnapi.LogDestination{CloudWatchLogsLogGroup: group})
		}
	}

	return out
}

// arnFields is the number of colon-separated fields of an ARN, the last being
// the resource, which may hold colons itself.
const arnFields = 6

// arnResourceType is the field of a Step Functions ARN that names its
// resource type: stateMachine, execution or express.
const arnResourceType = 5

// logGroupRef names a log group in its account and region.
type logGroupRef struct {
	account, region, name string
}

// logGroup is the log group a configuration delivers to. ok is false when
// logging is off or the destination is not a log group ARN, which LocalStack
// does not check.
func (l *logging) logGroup() (logGroupRef, bool) {
	if l.Level == logOff || len(l.Destinations) != 1 {
		return logGroupRef{}, false
	}

	parts := strings.SplitN(l.Destinations[0], ":", arnFields)
	if len(parts) < arnFields || parts[0] != "arn" || parts[3] == "" || parts[4] == "" {
		return logGroupRef{}, false
	}

	resource := parts[5]
	if i := strings.LastIndex(resource, "log-group:"); i >= 0 {
		resource = resource[i+len("log-group:"):]
	}

	name, _, _ := strings.Cut(resource, ":")

	return logGroupRef{account: parts[4], region: parts[3], name: name}, true
}

// checkLogGroup checks that the log group a configuration delivers to exists by
// creating the validation stream in it, as AWS does. A stream that is already
// there passes. With no handler bound, or CloudWatch Logs not enabled, it
// passes, as nothing can be checked.
func (p *Provider) checkLogGroup(ctx context.Context, l *logging) error {
	group, ok := l.logGroup()
	if !ok {
		return nil
	}

	body, err := json.Marshal(logsRequest{LogGroupName: group.name, LogStreamName: validationStream})
	if err != nil {
		return awserr.Internal("encode CreateLogStream: " + err.Error())
	}

	resp, err := p.logs.Do(ctx, inproc.Call{
		Account: group.account, Region: group.region, Service: logsService, Target: logsTarget,
		ContentType: logsContentType, Body: body,
	})

	switch {
	case errors.Is(err, inproc.ErrNotBound) || err == nil && resp.NotEnabled():
		return nil
	case err != nil:
		return awserr.Internal("logs CreateLogStream: " + err.Error())
	case resp.OK() || errorType(resp.Body) == "ResourceAlreadyExistsException":
		return nil
	default:
		return errNoDestination
	}
}

// errorType is the type of an error answer, without its namespace, empty when
// the body names none.
func errorType(body []byte) string {
	var failure struct {
		Type string `json:"__type"`
	}

	_ = json.Unmarshal(body, &failure)

	if i := strings.LastIndexByte(failure.Type, '#'); i >= 0 {
		return failure.Type[i+1:]
	}

	return failure.Type
}
