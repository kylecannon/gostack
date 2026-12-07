package asl

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// serviceTasks are the optimized service integrations this emulator runs, by
// the service an arn:aws:states:::<service>:<action> resource names. Another
// integration is one entry here and its calls in the host's Call.
var serviceTasks = map[string]*serviceTask{
	lambdaService: {
		actions: map[string]*serviceAction{
			"invoke": {
				params: map[string]paramKind{
					"ClientContext": paramString, "FunctionName": paramString, "InvocationType": paramString,
					"Qualifier": paramString, "Payload": paramPayload, "LogType": paramString,
				},
				members: lambdaInvokeMembers,
				result:  lambdaResponse,
			},
		},
		callbacks: true,
		failure:   lambdaServiceFailure,
	},
	"sqs": {
		actions: map[string]*serviceAction{
			"sendmessage": {
				params: map[string]paramKind{
					"DelaySeconds": paramOther, "MessageAttributes": paramAttributes, "MessageBody": paramString,
					"MessageDeduplicationId": paramString, "MessageGroupId": paramString, "QueueUrl": paramString,
				},
				members: []string{
					"MD5OfMessageBody", "MD5OfMessageAttributes", "MD5OfMessageSystemAttributes", "MessageId",
					"SequenceNumber",
				},
				rename: map[string]string{
					"Md5OfMessageBody": "MD5OfMessageBody", "Md5OfMessageAttributes": "MD5OfMessageAttributes",
				},
			},
		},
		callbacks: true,
		failure:   sqsFailure,
	},
}

// lambdaInvokeMembers are the members of Lambda's InvocationResponse.
var lambdaInvokeMembers = []string{"StatusCode", "FunctionError", "LogResult", "Payload", "ExecutedVersion"}

// serviceTask is an optimized service integration: LocalStack's
// StateTaskService subclass for the service.
type serviceTask struct {
	// actions are the actions it runs, by their name in lower case.
	actions map[string]*serviceAction
	// callbacks is whether it supports .waitForTaskToken.
	callbacks bool
	// failure is the failure an error of a call fails the task with, nil for
	// the default TaskFailed States.Runtime.
	failure func(r taskResource, err error) *Failure
}

// serviceAction is one action of a service integration.
type serviceAction struct {
	// params are the parameters it takes, by their exact name, and how the
	// call reads each; any other is dropped. nil takes every parameter.
	params map[string]paramKind
	// members are the members of the action's output shape, which the answer
	// renames to Step Functions' casing.
	members []string
	// rename renames members of the answer once they are cased.
	rename map[string]string
	// result reads the answer of a call the integration made, nil to take it
	// as it is. A mocked answer skips it.
	result func(out any) (any, error)
}

// paramKind is how a call reads a parameter: what LocalStack's request
// normalisation turns its value into.
type paramKind int

const (
	paramOther paramKind = iota
	// paramString is a string shape: any other value is sent as its JSON.
	paramString
	// paramPayload is a Lambda payload: LocalStack's to_payload_type.
	paramPayload
	// paramAttributes is SQS's MessageAttributes, whose values' StringValue
	// and DataType are strings.
	paramAttributes
)

func (s *serviceTask) action(name string) *serviceAction {
	return s.actions[strings.ToLower(name)]
}

// filter is params without the parameters the action does not take.
func (s *serviceTask) filter(action string, params any) any {
	o, ok := params.(*Object)
	if !ok {
		return params
	}

	a := s.action(action)
	out := NewObject()

	for _, k := range o.Keys() {
		if _, ok := a.params[k]; ok || a.params == nil {
			v, _ := o.Get(k)
			out.Set(k, v)
		}
	}

	return out
}

// normalize is the parameters a call sends: raw with each value read as its
// parameter's kind.
func (s *serviceTask) normalize(action string, raw any) any {
	o, ok := clone(raw).(*Object)
	if !ok {
		return raw
	}

	a := s.action(action)

	for _, k := range o.Keys() {
		v, _ := o.Get(k)

		switch a.params[k] {
		case paramString:
			o.Set(k, stringShape(v))
		case paramPayload:
			o.Set(k, payloadOf(v))
		case paramAttributes:
			attrs, _ := v.(*Object)
			for _, name := range attrs.keysOrNone() {
				av, _ := attrs.Get(name)
				if ao, ok := av.(*Object); ok {
					for _, f := range []string{"StringValue", "DataType"} {
						if fv, ok := ao.Get(f); ok {
							ao.Set(f, stringShape(fv))
						}
					}
				}
			}
		default:
		}
	}

	return o
}

// keysOrNone is o's keys, none for a nil o.
func (o *Object) keysOrNone() []string {
	if o == nil {
		return nil
	}

	return o.Keys()
}

// stringShape is v as a string shape reads it: a string as it is, anything
// else as its JSON. A null stays null.
func stringShape(v any) any {
	if v == nil {
		return nil
	}

	if s, ok := v.(string); ok {
		return s
	}

	return Spaced(v)
}

// response is the answer of a call or a mock as the task's output: the
// output shape's members renamed to Step Functions' casing, after the other
// keys.
func (s *serviceTask) response(action string, out any) any {
	o, ok := out.(*Object)
	if !ok {
		return out
	}

	a := s.action(action)

	for _, k := range o.Keys() {
		if !slices.Contains(a.members, k) {
			continue
		}

		v, _ := o.Get(k)
		o.Delete(k)
		o.Set(sfnCased(k), v)
	}

	for _, from := range []string{"Md5OfMessageBody", "Md5OfMessageAttributes"} {
		to, ok := a.rename[from]
		if !ok {
			continue
		}

		if v, ok := o.Get(from); ok {
			o.Delete(from)
			o.Set(to, v)
		}
	}

	return o
}

// sfnCased is LocalStack's _to_sfn_cased: name to snake case, then to camel
// case, so MD5OfMessageBody becomes Md5OfMessageBody.
func sfnCased(name string) string {
	r := []rune(name)

	var b strings.Builder

	for i, c := range r {
		lowerOrDigitBefore := i > 0 && (unicode.IsLower(r[i-1]) || unicode.IsDigit(r[i-1]))
		lowerAfter := i+1 < len(r) && unicode.IsLower(r[i+1])

		if unicode.IsUpper(c) && (lowerOrDigitBefore || (i > 0 && lowerAfter)) {
			b.WriteByte('_')
		}

		b.WriteRune(c)
	}

	snake := strings.ToLower(strings.ReplaceAll(b.String(), "__", "_"))

	var out strings.Builder

	for part := range strings.SplitSeq(snake, "_") {
		out.WriteString(pyTitle(part))
	}

	return out.String()
}

// pyTitle is Python's str.title: each run of letters starts upper case and
// goes on lower case.
func pyTitle(s string) string {
	var b strings.Builder

	prevLetter := false

	for _, c := range s {
		if unicode.IsLetter(c) {
			if prevLetter {
				b.WriteRune(unicode.ToLower(c))
			} else {
				b.WriteRune(unicode.ToUpper(c))
			}

			prevLetter = true

			continue
		}

		b.WriteRune(c)

		prevLetter = false
	}

	return b.String()
}

// payloadOf is a Lambda payload as LocalStack's to_payload_type sends it: a
// string that is JSON as it is, any other value as its JSON.
func payloadOf(v any) string {
	if v == nil {
		return "{}"
	}

	if s, ok := v.(string); ok {
		_, err := ParseJSON(s)
		if err == nil {
			return s
		}
	}

	return Spaced(v)
}

// lambdaFunctionError is LocalStack's LambdaFunctionErrorException: the
// function ran and failed, with this payload.
type lambdaFunctionError struct {
	payload string
}

func (e *lambdaFunctionError) Error() string { return e.payload }

// errorType is the errorType the payload names, "Exception" when it names
// none.
func (e *lambdaFunctionError) errorType() string {
	v, err := ParseJSON(e.payload)
	if err == nil {
		if o, ok := v.(*Object); ok {
			if t, ok := o.Get("errorType"); ok {
				return pyStr(t)
			}
		}
	}

	return "Exception"
}

// lambdaResponse reads the answer of a Lambda Invoke: a function error fails
// the task, and only the members of an InvocationResponse are kept.
func lambdaResponse(out any) (any, error) {
	o, ok := out.(*Object)
	if !ok {
		return out, nil
	}

	if fe, ok := o.Get("FunctionError"); ok && fe != nil && fe != "" {
		payload, _ := o.Get("Payload")

		return nil, &lambdaFunctionError{payload: Compact(payload)}
	}

	kept := NewObject()

	for _, k := range o.Keys() {
		if slices.Contains(lambdaInvokeMembers, k) {
			v, _ := o.Get(k)
			kept.Set(k, v)
		}
	}

	return kept, nil
}

// lambdaServiceFailure is the failure of a lambda:invoke task's call.
func lambdaServiceFailure(r taskResource, err error) *Failure {
	var errName, cause string

	if fe, ok := errors.AsType[*lambdaFunctionError](err); ok {
		errName, cause = fe.errorType(), fe.payload
	} else if se, ok := errors.AsType[*ServiceError](err); ok {
		errName = "Lambda." + se.Code
		cause = se.Message + " (Service: AWSLambda; Status Code: " + strconv.Itoa(se.Status) + "; Error Code: " +
			se.Code + "; Request ID: " + se.RequestID + "; Proxy: null)"
	} else {
		return nil
	}

	return &Failure{
		Event: evTaskFailed, Name: new(errName), Cause: new(cause), Resource: new(r.name()),
		ResourceType: new(r.service),
	}
}

// lambdaFunctionFailure is the failure of a task whose resource is a Lambda
// function's ARN: LocalStack's StateTaskLambda._from_error.
func lambdaFunctionFailure(err error) *Failure {
	if fe, ok := errors.AsType[*lambdaFunctionError](err); ok {
		return &Failure{Event: evLambdaFailed, Name: new(fe.errorType()), Cause: new(fe.payload)}
	}

	if se, ok := errors.AsType[*ServiceError](err); ok {
		return &Failure{Event: evLambdaFailed, Name: new("Exception"), Cause: new(se.Message)}
	}

	return &Failure{Event: evLambdaFailed, Name: new(statesTaskFailed), Cause: new(err.Error()), States: true}
}

// sqsFailure is the failure of an sqs task's call.
func sqsFailure(r taskResource, err error) *Failure {
	se, ok := errors.AsType[*ServiceError](err)
	if !ok {
		return nil
	}

	return &Failure{
		Event: evTaskFailed, Name: new("SQS.SdkClientException"), Cause: new(se.Message),
		Resource: new(r.name()), ResourceType: new(r.service),
	}
}
