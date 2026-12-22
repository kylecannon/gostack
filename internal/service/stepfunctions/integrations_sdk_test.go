package stepfunctions_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// oneTask is a machine of one Task state of resource with params, which ends.
func oneTask(resource, params string) string {
	return `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"` + resource + `",` +
		`"Parameters":` + params + `,"End":true}}}`
}

// createTopic creates an SNS topic of name and returns its ARN.
func (l *local) createTopic(name string) string {
	l.t.Helper()

	form := url.Values{"Action": {"CreateTopic"}, "Version": {"2010-03-31"}, "Name": {name}}
	req := httptest.NewRequestWithContext(l.t.Context(), http.MethodPost, "/", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/sns"+
		"/aws4_request, SignedHeaders=host, Signature=x")

	rec := httptest.NewRecorder()
	l.h.ServeHTTP(rec, req)
	require.Equal(l.t, http.StatusOK, rec.Code, rec.Body.String())

	m := regexp.MustCompile(`<TopicArn>([^<]+)</TopicArn>`).FindStringSubmatch(rec.Body.String())
	require.Len(l.t, m, 2, rec.Body.String())

	return m[1]
}

// decode parses the JSON text into a map.
func decode(t *testing.T, text string) map[string]any {
	t.Helper()

	out := map[string]any{}
	require.NoError(t, json.Unmarshal([]byte(text), &out), text)

	return out
}

// run starts a machine of definition with input and waits for its end.
func (l *local) run(name, definition, input string) map[string]any {
	l.t.Helper()

	return l.awaitEndReal(l.start(l.machine(name, definition, nil), input, nil))
}

// TestIntegrationAnswers runs one Task state of each integration that answers,
// and checks the output it leaves.
func TestIntegrationAnswers(t *testing.T) {
	l := withServices(t, stepfunctions.New(nil))
	l.createTable()
	l.s3(http.MethodPut, "/data", "")

	topic := l.createTopic("news")

	cases := []struct {
		name, definition, input, want string
	}{
		{
			name: nameSDKDynamo, input: `{}`,
			definition: `{"StartAt":"Put","States":{
				"Put":{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:dynamodb:putItem",
					"Parameters":{"TableName":"` + tableName + `","Item":{"id":{"S":"2"},"n":{"N":"7"}}},
					"ResultPath":null,"Next":"Get"},
				"Get":{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:dynamodb:getItem",
					"Parameters":{"TableName":"` + tableName + `","Key":{"id":{"S":"2"}}},"End":true}}}`,
			want: `{"Item":{"id":{"S":"2"},"n":{"N":"7"}}}`,
		},
		{
			name: nameSDKS3, input: `{"Body":{"a":1}}`,
			definition: `{"StartAt":"Put","States":{
				"Put":{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:s3:putObject",
					"Parameters":{"Bucket":"data","Key":"k","Body.$":"$.Body"},"ResultPath":null,"Next":"Get"},
				"Get":{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:s3:getObject",
					"Parameters":{"Bucket":"data","Key":"k"},"ResultSelector":{"Body.$":"$.Body"},"End":true}}}`,
			want: `{"Body":"{\"a\":1}"}`,
		},
		{
			name: "sdk-secretsmanager", input: `{}`,
			definition: oneTask("arn:aws:states:::aws-sdk:secretsmanager:listSecrets", `{}`),
			want:       `{"SecretList":[]}`,
		},
		{
			name: nameSNS, input: `{"m":"hi"}`,
			definition: oneTask("arn:aws:states:::sns:publish",
				`{"TopicArn":"`+topic+`","Message.$":"$.m"}`),
		},
	}

	for _, c := range cases {
		out := l.run(c.name, c.definition, c.input)
		require.Equal(t, statusDone, out[kStatus], "%s: %v", c.name, out)

		if c.want != "" {
			require.JSONEq(t, c.want, str(t, out[kOutput]), c.name)
		}
	}
}

// TestSDKPutObjectChecksum puts an object with a named checksum algorithm:
// boto3 sends that algorithm's sum, and S3 answers it back.
func TestSDKPutObjectChecksum(t *testing.T) {
	l := withServices(t, stepfunctions.New(nil))
	l.s3(http.MethodPut, "/data", "")

	out := l.run("put", oneTask("arn:aws:states:::aws-sdk:s3:putObject",
		`{"Bucket":"data","Key":"k","Body":"text data","ChecksumAlgorithm":"SHA256"}`), `{}`)
	require.Equal(t, statusDone, out[kStatus], "%v", out)

	// The SHA256, in base64, of the body LocalStack sends: a string given for
	// a blob goes as its JSON, "\"text data\"". Step Functions cases the
	// member ChecksumSha256.
	require.Equal(t, "4PP1esBviSs/+ZhXrPpamhhjUo/PG8o1OeYugte9zeE=",
		decode(t, str(t, out[kOutput]))["ChecksumSha256"], str(t, out[kOutput]))
}

// TestSNSPublishAnswer checks the publish answer: its message id and the
// SdkHttpMetadata LocalStack copies from the Java SDK are left out.
func TestSNSPublishAnswer(t *testing.T) {
	l := withServices(t, stepfunctions.New(nil))
	topic := l.createTopic("news")

	out := l.run("pub", oneTask("arn:aws:states:::sns:publish",
		`{"TopicArn":"`+topic+`","Message":{"a":1}}`), `{}`)
	require.Equal(t, statusDone, out[kStatus], "%v", out)
	require.Regexp(t, `^\{"MessageId":"[0-9a-f-]{36}"\}$`, str(t, out[kOutput]))
}

// TestIntegrationErrors runs one Task state whose call fails and checks the
// error and cause each integration names it with.
func TestIntegrationErrors(t *testing.T) {
	l := withServices(t, stepfunctions.New(nil))
	l.s3(http.MethodPut, "/data", "")

	reqID := `[0-9a-zA-Z-]+`
	cases := []struct {
		name, definition, err, cause string
	}{
		{
			name: "dynamodb", err: "DynamoDB.ResourceNotFoundException",
			definition: oneTask("arn:aws:states:::dynamodb:putItem",
				`{"TableName":"none","Item":{"id":{"S":"1"}}}`),
			cause: `.+ \(Service: AmazonDynamoDBv2; Status Code: 400; ` +
				`Error Code: ResourceNotFoundException; Request ID: ` + reqID + `; Proxy: null\)`,
		},
		{
			name: nameSDKDynamo, err: "DynamoDb.ResourceNotFoundException",
			definition: oneTask("arn:aws:states:::aws-sdk:dynamodb:putItem",
				`{"TableName":"none","Item":{"id":{"S":"1"}}}`),
			cause: `.+ \(Service: DynamoDb, Status Code: 400, Request ID: ` + reqID + `\)`,
		},
		{
			name: nameSDKS3, err: "S3.NoSuchKeyException",
			definition: oneTask("arn:aws:states:::aws-sdk:s3:getObject", `{"Bucket":"data","Key":"none"}`),
			cause: `The specified key does not exist. \(Service: S3, Status Code: 404, Request ID: ` + reqID +
				`, Extended Request ID: .+\)`,
		},
		{
			// A HEAD answer has no body: botocore names the error by its status
			// and reason phrase, which no exception shape has.
			name: "sdk-s3-head", err: "S3.S3Exception",
			definition: oneTask("arn:aws:states:::aws-sdk:s3:headObject", `{"Bucket":"data","Key":"none"}`),
			cause: `Not Found \(Service: S3, Status Code: 404, Request ID: ` + reqID +
				`, Extended Request ID: .+\)`,
		},
		{
			name: "sdk-sfn", err: "Sfn.InvalidTokenException",
			definition: oneTask("arn:aws:states:::aws-sdk:sfn:sendTaskSuccess",
				`{"TaskToken":"bogus","Output":"{}"}`),
			cause: `Invalid token \(Service: Sfn, Status Code: 400, Request ID: ` + reqID + `\)`,
		},
		{
			name: nameSNS, err: "SNS.NotFoundException",
			definition: oneTask("arn:aws:states:::sns:publish",
				`{"TopicArn":"arn:aws:sns:us-east-1:000000000000:none","Message":"m"}`),
			cause: `Topic does not exist \(Service: AmazonSNS; Status Code: 404; Error Code: NotFound; ` +
				`Request ID: ` + reqID + `; Proxy: null\)`,
		},
		{
			name: "states-start", err: "StepFunctions.StateMachineDoesNotExistException",
			definition: oneTask("arn:aws:states:::states:startExecution",
				`{"StateMachineArn":"`+arnPrefix+`none"}`),
			cause: `State Machine Does Not Exist: '` + regexp.QuoteMeta(arnPrefix) + `none' ` +
				`\(Service: AWSStepFunctions; Status Code: 400; Error Code: StateMachineDoesNotExist; ` +
				`Request ID: ` + reqID + `; Proxy: null\)`,
		},
	}

	for _, c := range cases {
		out := l.run(c.name, c.definition, `{}`)
		require.Equal(t, statusFailed, out[kStatus], "%s: %v", c.name, out)
		require.Equal(t, c.err, out[kError], c.name)
		require.Regexp(t, "^"+c.cause+"$", out[kCause], c.name)
	}
}

// TestStartExecutionSync runs a child machine through states:startExecution
// .sync and .sync:2: the parent waits for it, and takes its description,
// whose output .sync:2 parses; a failed child fails the task.
func TestStartExecutionSync(t *testing.T) {
	l := withServices(t, stepfunctions.New(nil))
	child := l.machine("child", `{"StartAt":"P","States":{"P":{"Type":"Pass","Result":{"r":1},"End":true}}}`, nil)
	failing := l.machine("failing", `{"StartAt":"F","States":{"F":{"Type":"Fail","Error":"E","Cause":"c"}}}`, nil)

	parent := func(suffix, machine string) string {
		return oneTask("arn:aws:states:::states:startExecution"+suffix,
			`{"StateMachineArn":"`+machine+`","Input":{"a":1}}`)
	}

	out := l.run("sync", parent(".sync", child), `{}`)
	require.Equal(t, statusDone, out[kStatus], "%v", out)
	desc := decode(t, str(t, out[kOutput]))
	require.Equal(t, statusDone, desc["Status"])
	require.Equal(t, `{"a":1}`, desc["Input"])
	require.Equal(t, `{"r":1}`, desc["Output"])

	out = l.run("sync2", parent(".sync:2", child), `{}`)
	require.Equal(t, statusDone, out[kStatus], "%v", out)
	desc = decode(t, str(t, out[kOutput]))
	require.Equal(t, map[string]any{"a": float64(1)}, desc["Input"])
	require.Equal(t, map[string]any{"r": float64(1)}, desc["Output"])

	out = l.run("sync-fail", parent(".sync", failing), `{}`)
	require.Equal(t, statusFailed, out[kStatus], "%v", out)
	require.Equal(t, "States.TaskFailed", out[kError])
	require.Contains(t, out[kCause], `"Status": "FAILED"`)
}
