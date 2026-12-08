package stepfunctions_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kylecannon/gostack/internal/blob"
	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/dynamodb"
	"github.com/kylecannon/gostack/internal/service/s3"
	"github.com/kylecannon/gostack/internal/service/secretsmanager"
	"github.com/kylecannon/gostack/internal/service/sns"
	"github.com/kylecannon/gostack/internal/service/sqs"
	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

const (
	// gatewayListen and localHost are the gateway's listen address and the
	// host it hands out.
	gatewayListen  = "0.0.0.0:4566"
	localHost      = "localhost.localstack.cloud:4566"
	tableName      = "items"
	kTableName     = "TableName"
	kAttributeName = "AttributeName"
	signStates     = "states"
	nameDynamo     = "dynamodb"
	nameSNS        = "sns"
	nameSDKDynamo  = "sdk-dynamodb"
	nameSDKS3      = "sdk-s3"
	amzJSON11      = "application/x-amz-json-1.1"
	dynamoDBTarget = "DynamoDB_20120810"
)

// withServices serves p with the services its integrations call, each of its
// own: DynamoDB, SQS, SNS, S3 and Secrets Manager.
func withServices(t *testing.T, p *stepfunctions.Provider) *local {
	t.Helper()

	return &local{t: t, h: servicesHandler(t, p)}
}

func servicesHandler(tb testing.TB, p *stepfunctions.Provider) http.Handler {
	tb.Helper()

	queues := sqs.New(func() sqs.Settings { return sqs.Settings{Host: localHost} },
		func(string) {})
	tb.Cleanup(queues.Close)

	tables := dynamodb.New(func() dynamodb.Settings { return dynamodb.Settings{} }, func(string) {})
	topics := sns.New(func() sns.Settings { return sns.Settings{} }, func(string) {})
	store := s3.New(func() s3.Settings { return s3.Settings{LocalstackHost: localHost} },
		blob.NewEphemeral(tb.TempDir()))
	tb.Cleanup(func() { store.Close(context.Background()) })

	settings := func() gateway.Settings { return gateway.Settings{Listen: []string{gatewayListen}} }
	regs := []service.Registration{
		p.Registration(), queues.Registration(), tables.Registration(), topics.Registration(),
		store.Registration(), secretsmanager.New(func(string) {}).Registration(),
	}
	g, err := gateway.New(settings, regs, nil, nil)
	require.NoError(tb, err)

	h := g.Handler()

	for _, r := range regs {
		if r.Bind != nil {
			r.Bind(h)
		}
	}

	return h
}

// jsonCall sends a json call to the service signing names, which must
// succeed.
func (l *local) jsonCall(signing, contentType, target string, body any) map[string]any {
	l.t.Helper()

	payload, err := json.Marshal(body)
	require.NoError(l.t, err)

	req := httptest.NewRequestWithContext(l.t.Context(), http.MethodPost, "/", bytes.NewReader(payload))
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-Amz-Target", target)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/"+signing+
		"/aws4_request, SignedHeaders=host, Signature=x")

	rec := httptest.NewRecorder()
	l.h.ServeHTTP(rec, req)
	require.Equal(l.t, http.StatusOK, rec.Code, "%s: %s", target, rec.Body.String())

	out := map[string]any{}
	require.NoError(l.t, json.Unmarshal(rec.Body.Bytes(), &out))

	return out
}

func (l *local) createTable() {
	l.t.Helper()

	l.jsonCall("dynamodb", amzJSON10, dynamoDBTarget+".CreateTable", createTable)
}

// createTable creates the table of string key id.
var createTable = obj{
	kTableName:             tableName,
	"KeySchema":            []obj{{kAttributeName: "id", "KeyType": "HASH"}},
	"AttributeDefinitions": []obj{{kAttributeName: "id", "AttributeType": "S"}},
	"BillingMode":          "PAY_PER_REQUEST",
}

// putThenSend puts the input's item into the table, reads it back, and sends
// its name to the queue.
const putThenSend = `{"StartAt":"Put","States":{
	"Put":{"Type":"Task","Resource":"arn:aws:states:::dynamodb:putItem",
		"Parameters":{"TableName":"` + tableName + `","Item":{"id":{"S.$":"$.id"},"name":{"S.$":"$.name"}}},
		"ResultPath":"$.put","Next":"Get"},
	"Get":{"Type":"Task","Resource":"arn:aws:states:::dynamodb:getItem",
		"Parameters":{"TableName":"` + tableName + `","Key":{"id":{"S.$":"$.id"}}},
		"ResultPath":"$.got","Next":"Send"},
	"Send":{"Type":"Task","Resource":"arn:aws:states:::sqs:sendMessage",
		"Parameters":{"QueueUrl":"` + queueURL + `","MessageBody.$":"$.got.Item.name.S"},"End":true}}}`

// TestDynamoDBItemReachesSQS runs a machine that puts an item into a DynamoDB
// table and sends it on to an SQS queue: it succeeds, and the queue holds the
// message.
func TestDynamoDBItemReachesSQS(t *testing.T) {
	l := withServices(t, stepfunctions.New(nil))
	l.createTable()
	l.sqsCall("CreateQueue", obj{kQueueName: queueName})

	exec := l.start(l.machine("put-send", putThenSend, nil), `{"id":"1","name":"ada"}`, nil)
	out := l.awaitEndReal(exec)
	require.Equal(t, statusDone, out[kStatus], "%v", out)

	require.Equal(t, "ada", l.receive())

	got := l.details(exec, evTaskSucceeded, "taskSucceededEventDetails")
	require.Equal(t, "dynamodb", got["resourceType"])
	require.Equal(t, "putItem", got["resource"])
	require.Equal(t, "{}", got["output"])

	item := l.jsonCall("dynamodb", amzJSON10, dynamoDBTarget+".GetItem",
		obj{kTableName: tableName, "Key": obj{"id": obj{"S": "1"}}})
	require.Equal(t, map[string]any{"id": map[string]any{"S": "1"}, "name": map[string]any{"S": "ada"}}, item["Item"])
}
