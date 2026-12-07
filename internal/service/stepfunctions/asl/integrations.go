package asl

import (
	"cmp"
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
	dynamodbService: {
		actions: map[string]*serviceAction{
			"getitem": {params: paramSet(
				"Key", "TableName", "AttributesToGet", "ConsistentRead", "ExpressionAttributeNames",
				"ProjectionExpression", "ReturnConsumedCapacity",
			)},
			"putitem": {params: paramSet(
				"Item", "TableName", "ConditionalOperator", "ConditionExpression", "Expected",
				"ExpressionAttributeNames", "ExpressionAttributeValues", "ReturnConsumedCapacity",
				"ReturnItemCollectionMetrics", "ReturnValues",
			)},
			"deleteitem": {params: paramSet(
				"Key", "TableName", "ConditionalOperator", "ConditionExpression", "Expected",
				"ExpressionAttributeNames", "ExpressionAttributeValues", "ReturnConsumedCapacity",
				"ReturnItemCollectionMetrics", "ReturnValues",
			)},
			"updateitem": {params: paramSet(
				"Key", "TableName", "AttributeUpdates", "ConditionalOperator", "ConditionExpression", "Expected",
				"ExpressionAttributeNames", "ExpressionAttributeValues", "ReturnConsumedCapacity",
				"ReturnItemCollectionMetrics", "ReturnValues", "UpdateExpression",
			)},
		},
		generic: true,
		failure: dynamodbFailure,
	},
	"sns": {
		actions: map[string]*serviceAction{
			"publish": {params: paramSet(
				"Message", "MessageAttributes", "MessageStructure", "MessageDeduplicationId", "MessageGroupId",
				"PhoneNumber", "Subject", "TargetArn", "TopicArn",
			)},
		},
		callbacks: true,
		generic:   true,
		failure:   snsFailure,
	},
	statesService: {
		actions: map[string]*serviceAction{
			"startexecution": {params: paramSet("Input", "Name", "StateMachineArn"), prepare: executionInput},
		},
		callbacks: true,
		sync:      true,
		generic:   true,
		failure:   statesFailure,
	},
	awsSDK: {callbacks: true, generic: true, failure: awsSDKFailure},
}

// awsSDK is the service of the aws-sdk integrations:
// arn:aws:states:::aws-sdk:<service>:<action>.
const awsSDK = "aws-sdk"

// anyAction is the action of an integration that runs every action of its
// service and takes every parameter.
var anyAction = &serviceAction{}

// paramSet is the parameters names, each read as the host reads it.
func paramSet(names ...string) map[string]paramKind {
	out := make(map[string]paramKind, len(names))
	for _, n := range names {
		out[n] = paramOther
	}

	return out
}

// executionInput is the Input of a states:startExecution call as LocalStack
// sends it: anything but a string as its compact JSON, and {} when there is
// none.
func executionInput(params *Object) {
	v, _ := params.Get("Input")
	if _, ok := v.(string); ok {
		return
	}

	if v == nil {
		v = NewObject()
	}

	params.Set("Input", Compact(v))
}

// lambdaInvokeMembers are the members of Lambda's InvocationResponse.
var lambdaInvokeMembers = []string{"StatusCode", "FunctionError", "LogResult", "Payload", "ExecutedVersion"}

// serviceTask is an optimized service integration: LocalStack's
// StateTaskService subclass for the service.
type serviceTask struct {
	// actions are the actions it runs, by their name in lower case; nil runs
	// every action, with every parameter.
	actions map[string]*serviceAction
	// callbacks is whether it supports .waitForTaskToken.
	callbacks bool
	// sync is whether it supports .sync and .sync:2.
	sync bool
	// generic is whether the host reads its parameters and answers from the
	// service's model: its calls send the parameters as they are, and
	// Host.Normalize cases its answers.
	generic bool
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
	// prepare changes the parameters of a call before they are sent, nil for
	// none.
	prepare func(params *Object)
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

// supports reports whether the integration runs with the pattern condition
// names, "" for none.
func (s *serviceTask) supports(condition string) bool {
	switch condition {
	case "":
		return true
	case waitForTaskToken:
		return s.callbacks
	case syncPattern, sync2Pattern:
		return s.sync
	default:
		return false
	}
}

func (s *serviceTask) action(name string) *serviceAction {
	if s.actions == nil {
		return anyAction
	}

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

	if a.prepare != nil {
		a.prepare(o)
	}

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
		o.Set(SFNCased(k), v)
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

// SFNCased is LocalStack's _to_sfn_cased, the name Step Functions gives a
// member of a service's answer: name to snake case, then to camel case, so
// MD5OfMessageBody becomes Md5OfMessageBody.
func SFNCased(name string) string {
	var out strings.Builder

	for part := range strings.SplitSeq(SnakeCase(name), "_") {
		out.WriteString(pyTitle(part))
	}

	return out.String()
}

// SnakeCase is LocalStack's camel_to_snake_case: an underscore before each
// upper case letter that follows a lower case letter or a digit, or that
// starts a word, then lower case, so ListObjectsV2 becomes list_objects_v2.
func SnakeCase(name string) string {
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

	return strings.ToLower(strings.ReplaceAll(b.String(), "__", "_"))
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

// taskFailure is the TaskFailed of r's call with errName and cause.
func taskFailure(r taskResource, errName, cause string) *Failure {
	return &Failure{
		Event: evTaskFailed, Name: new(errName), Cause: new(cause), Resource: new(r.name()),
		ResourceType: new(r.service),
	}
}

// javaCause is the cause the Java SDK gives a service's error, which the
// optimized integrations copy: the message, then the details of the answer.
func javaCause(se *ServiceError, service string) string {
	details := []string{
		"Service: " + service, "Status Code: " + strconv.Itoa(se.Status), "Error Code: " + se.Code,
		"Request ID: " + se.RequestID, "Proxy: null",
	}
	if se.HostID != "" && service == "AWSStepFunctions" {
		details = append(details, "Extended Request ID: "+se.HostID)
	}

	return se.Message + " (" + strings.Join(details, "; ") + ")"
}

// withException is name with "Exception" after it, unless it ends so.
func withException(name string) string {
	if strings.HasSuffix(name, "Exception") {
		return name
	}

	return name + "Exception"
}

// dynamodbFailure is the failure of a dynamodb task's call: any error that is
// not the service's is DynamoDB.AmazonDynamoDBException.
func dynamodbFailure(r taskResource, err error) *Failure {
	se, ok := errors.AsType[*ServiceError](err)
	if !ok {
		return taskFailure(r, "DynamoDB.AmazonDynamoDBException", err.Error())
	}

	return taskFailure(r, "DynamoDB."+se.Code, javaCause(se, "AmazonDynamoDBv2"))
}

// snsFailure is the failure of an sns task's call.
func snsFailure(r taskResource, err error) *Failure {
	se, ok := errors.AsType[*ServiceError](err)
	if !ok {
		return nil
	}

	return taskFailure(r, "SNS."+withException(se.Code), javaCause(se, "AmazonSNS"))
}

// statesFailure is the failure of a states task's call.
func statesFailure(r taskResource, err error) *Failure {
	se, ok := errors.AsType[*ServiceError](err)
	if !ok {
		return nil
	}

	return taskFailure(r, "StepFunctions."+se.Code+"Exception", javaCause(se, "AWSStepFunctions"))
}

// awsSDKServiceNames are the names aws-sdk errors give services whose
// serviceId they do not use, by the service's name in lower case.
var awsSDKServiceNames = map[string]string{dynamodbService: "DynamoDb", "sfn": "Sfn"}

// awsSDKFailure is the failure of an aws-sdk task's call: the service's name
// and the exception botocore raised, with the answer's details.
func awsSDKFailure(r taskResource, err error) *Failure {
	se, ok := errors.AsType[*ServiceError](err)
	if !ok {
		return nil
	}

	service := awsSDKServiceNames[strings.ToLower(r.api)]
	if service == "" {
		service = cmp.Or(se.Service, r.api)
	}

	errName := withException(service + "." + cmp.Or(se.Exception, service))

	details := []string{
		"Service: " + service, "Status Code: " + strconv.Itoa(se.Status), "Request ID: " + se.RequestID,
	}
	if se.HostID != "" {
		details = append(details, "Extended Request ID: "+se.HostID)
	}

	return taskFailure(r, errName, se.Message+" ("+strings.Join(details, ", ")+")")
}
