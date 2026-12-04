package stepfunctions

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"strings"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

// CloudWatch Logs operations an execution's log calls.
const (
	logsPutEvents    = "Logs_20140328.PutLogEvents"
	logsCreateStream = "Logs_20140328.CreateLogStream"
)

// Logging levels.
const (
	logAll   = "ALL"
	logError = "ERROR"
	logFatal = "FATAL"
)

// errorEvents are the event types an ERROR level logs, as LocalStack's
// _ERROR_LOG_EVENT_TYPES lists them.
var errorEvents = map[string]bool{
	"ExecutionAborted": true, "ExecutionFailed": true, "ExecutionTimedOut": true, "FailStateEntered": true,
	"LambdaFunctionFailed": true, "LambdaFunctionScheduleFailed": true, "LambdaFunctionStartFailed": true,
	"LambdaFunctionTimedOut": true, "MapStateAborted": true, "MapStateFailed": true, "MapIterationAborted": true,
	"MapIterationFailed": true, "MapRunAborted": true, "MapRunFailed": true, "ParallelStateAborted": true,
	"ParallelStateFailed": true, "TaskFailed": true, "TaskStartFailed": true, "TaskStateAborted": true,
	"TaskSubmitFailed": true, "TaskTimedOut": true, "WaitStateAborted": true,
}

// fatalEvents are the event types a FATAL level logs.
var fatalEvents = map[string]bool{"ExecutionAborted": true, "ExecutionFailed": true, "ExecutionTimedOut": true}

// executionLog writes the events of one execution to the log group its
// machine's logging configuration names, in one stream for each machine.
type executionLog struct {
	p           *Provider
	execution   string
	group       logGroupRef
	stream      string
	level       string
	includeData bool
}

// executionLog is the log of e, ok false when its machine logs nothing.
func (p *Provider) executionLog(e *execution) (*executionLog, bool) {
	group, ok := e.body.Logging.logGroup()
	if !ok {
		return nil, false
	}

	return &executionLog{
		p: p, execution: e.arn, group: group, stream: logStream(e.instanceARN), level: e.body.Logging.Level,
		includeData: e.body.Logging.IncludeExecutionData,
	}, true
}

// logStream is the stream the executions of the machine or version arn log
// to. LocalStack names it "states/<ARN>", which CloudWatch Logs refuses: a
// stream name holds no colon. Each colon is a slash here, and the name still
// sorts after the validation stream, as LocalStack's tests read the last.
func logStream(arn string) string {
	return "states/" + strings.ReplaceAll(arn, ":", "/")
}

// logs reports whether the level records an event of type typ.
func (l *executionLog) logs(typ string) bool {
	switch l.level {
	case logAll:
		return true
	case logError:
		return errorEvents[typ]
	case logFatal:
		return fatalEvents[typ]
	}

	return false
}

type logEvent struct {
	Timestamp int64  `json:"timestamp"`
	Message   string `json:"message"`
}

// publish writes the events the level records. The stream is made on the
// first write that finds it missing. A failure loses the events, as in
// LocalStack: logging never fails an execution.
func (l *executionLog) publish(events []*sfnapi.HistoryEvent) {
	batch := make([]logEvent, 0, len(events))

	for _, ev := range events {
		if l.logs(deref(ev.Type)) {
			batch = append(batch, logEvent{Timestamp: ev.Timestamp.UnixMilli(), Message: l.message(ev)})
		}
	}

	if len(batch) == 0 {
		return
	}

	put := logsRequest{LogGroupName: l.group.name, LogStreamName: l.stream, LogEvents: batch}
	if l.call(logsPutEvents, put) != "ResourceNotFoundException" {
		return
	}

	created := l.call(logsCreateStream, logsRequest{LogGroupName: l.group.name, LogStreamName: l.stream})
	if created != "" && created != "ResourceAlreadyExistsException" {
		return
	}

	l.call(logsPutEvents, put)
}

// logsRequest is the body of a CreateLogStream or PutLogEvents call.
type logsRequest struct {
	LogGroupName  string     `json:"logGroupName"`
	LogStreamName string     `json:"logStreamName"`
	LogEvents     []logEvent `json:"logEvents,omitempty"`
}

// call makes one CloudWatch Logs call and returns the type of its error, ""
// when it succeeded or could not be made.
func (l *executionLog) call(target string, body logsRequest) string {
	data, err := json.Marshal(body)
	if err != nil {
		return ""
	}

	resp, err := l.p.logs.Do(context.Background(), inproc.Call{
		Account: l.group.account, Region: l.group.region, Service: logsService, Target: target,
		ContentType: logsContentType, Body: data,
	})
	if err != nil || resp.OK() || resp.NotEnabled() {
		return ""
	}

	return errorType(resp.Body)
}

// dataFields are the details an execution's log leaves out when its machine
// does not include execution data.
var dataFields = []string{"input", "inputDetails", "output", "outputDetails"}

// message is the record of ev as LocalStack's HistoryLog writes it.
func (l *executionLog) message(ev *sfnapi.HistoryEvent) string {
	rec := asl.NewObject()
	rec.Set("id", strconv.FormatInt(deref64(ev.Id), 10))
	rec.Set("previous_event_id", strconv.FormatInt(deref64(ev.PreviousEventId), 10))
	rec.Set("event_timestamp", isoFormat(ev.Timestamp.Time))
	rec.Set("type", deref(ev.Type))
	rec.Set("execution_arn", l.execution)

	if d, ok := l.details(ev); ok {
		rec.Set("details", d)
	}

	return asl.Spaced(rec)
}

// details are the details of ev as a record carries them, without the
// execution data unless the machine includes it.
func (l *executionLog) details(ev *sfnapi.HistoryEvent) (*asl.Object, bool) {
	d := asl.DetailsOf(ev)
	if d == nil {
		return nil, false
	}

	data, err := json.Marshal(d)
	if err != nil {
		return nil, false
	}

	v, err := asl.ParseJSON(string(data))
	if err != nil {
		return nil, false
	}

	o, ok := v.(*asl.Object)
	if ok && !l.includeData {
		for _, k := range dataFields {
			o.Delete(k)
		}
	}

	return o, ok
}

func deref64(p *int64) int64 {
	if p == nil {
		return 0
	}

	return *p
}

// isoFormat is Python's datetime.isoformat of a UTC time: microseconds only
// when there are any, and the offset as +00:00.
func isoFormat(t time.Time) string {
	t = t.UTC()
	s := t.Format("2006-01-02T15:04:05")

	if us := t.Nanosecond() / int(time.Microsecond); us != 0 {
		s += fmt.Sprintf(".%06d", us)
	}

	return s + "+00:00"
}
