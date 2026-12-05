package lambda_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/dynamodb"
	"github.com/kylecannon/gostack/internal/service/dynamodbstreams"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/kylecannon/gostack/internal/service/sns"
	"github.com/kylecannon/gostack/internal/service/sqs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	mappingsPath             = "/2015-03-31/event-source-mappings/"
	mappedFunction           = "fn"
	fieldQueueName           = "QueueName"
	fieldFilters             = "Filters"
	fieldTableName           = "TableName"
	fieldAttributeName       = "AttributeName"
	fieldStartingPosition    = "StartingPosition"
	fieldReservedConcurrency = "ReservedConcurrentExecutions"
	headerAuthorization      = "Authorization"
	fieldFilterCriteria      = "FilterCriteria"
	streamedTable            = "items"
	fieldEventSourceARN      = "EventSourceArn"
	fieldQueueURL            = "QueueUrl"
	// pollWait is how long a test waits for a poller to act.
	pollWait = 20 * time.Second
	pollTick = 20 * time.Millisecond
)

// newMapper is a Provider whose functions run on fake, served beside SQS,
// SNS, DynamoDB, DynamoDB Streams and CloudWatch Logs, with its pollers paced
// fast and the function the tests map created and active.
func newMapper(t testing.TB, fake *fakeEngine) (*lambda.Provider, *client) {
	t.Helper()

	return newMapperWith(t, fake, 0)
}

// newMapperWith is newMapper with LAMBDA_RETRY_BASE_DELAY set to retryDelay.
func newMapperWith(t testing.TB, fake *fakeEngine, retryDelay time.Duration) (*lambda.Provider, *client) {
	t.Helper()

	initPath := filepath.Join(t.TempDir(), "init")
	require.NoError(t, os.WriteFile(initPath, []byte("#!/bin/true\n"), 0o600))

	c := &client{t: t}

	var mu sync.Mutex

	p := lambda.New(func() lambda.Settings {
		mu.Lock()
		defer mu.Unlock()

		host, port, _ := net.SplitHostPort(c.host)
		n, _ := strconv.Atoi(port)

		return lambda.Settings{
			Host: c.host, GatewayPort: n, HostnameFromLambda: host, KeepAlive: time.Hour,
			StartupTimeout: 5 * time.Second, InitPath: initPath, RetryBaseDelay: retryDelay,
		}
	}, func(string) {})
	lambda.SetTransitionDelay(p, time.Hour)
	lambda.SetConnect(p, func(context.Context) (lambda.Engine, error) { return fake, nil })
	lambda.SetPollScale(p, 0.02)

	ddb := dynamodb.New(func() dynamodb.Settings { return dynamodb.Settings{} }, func(string) {})
	regs := []service.Registration{
		p.Registration(), logs.New().Registration(), sqs.New(nil, func(string) {}).Registration(),
		ddb.Registration(), dynamodbstreams.New(ddb).Registration(), sns.New(nil, nil).Registration(),
	}

	settings := func() gateway.Settings { return gateway.Settings{Listen: []string{listenAddr}} }

	g, err := gateway.New(settings, regs, nil, nil)
	require.NoError(t, err)

	for _, reg := range regs {
		if reg.Bind != nil {
			reg.Bind(g.Handler())
		}
	}

	server := httptest.NewServer(g.Handler())

	t.Cleanup(func() {
		p.Close(context.Background())
		server.Close()

		for _, reg := range regs[1:] {
			if reg.Close != nil {
				reg.Close(context.Background())
			}
		}
	})

	u, err := url.Parse(server.URL)
	require.NoError(t, err)

	mu.Lock()
	c.p, c.url, c.host = p, server.URL, u.Host
	mu.Unlock()

	c.create(mappedFunction, zipOf(t, "x"), nil)
	c.active(mappedFunction)

	return p, c
}

// aws sends a json protocol call to the service signing as signing, and
// decodes its answer.
func (c *client) aws(signing, target string, body any) (int, obj) {
	c.t.Helper()

	raw, err := json.Marshal(body)
	require.NoError(c.t, err)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, c.url+"/", bytes.NewReader(raw))
	require.NoError(c.t, err)

	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	req.Header.Set("X-Amz-Target", target)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/"+signing+
		"/aws4_request, SignedHeaders=host, Signature=x")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)

	defer func() { _ = resp.Body.Close() }()

	out, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)

	decoded := obj{}
	if len(out) > 0 {
		require.NoError(c.t, json.Unmarshal(out, &decoded), string(out))
	}

	return resp.StatusCode, decoded
}

// queue creates a queue and returns its URL and ARN.
func (c *client) queue(name string) (string, string) {
	c.t.Helper()

	status, got := c.aws("sqs", "AmazonSQS.CreateQueue", obj{fieldQueueName: name})
	require.Equal(c.t, http.StatusOK, status, got)

	queueURL, _ := got[fieldQueueURL].(string)

	return queueURL, "arn:aws:sqs:us-east-1:000000000000:" + name
}

// send sends body to the queue.
func (c *client) send(queueURL, body string) {
	c.t.Helper()

	status, got := c.aws("sqs", "AmazonSQS.SendMessage", obj{fieldQueueURL: queueURL, "MessageBody": body})
	require.Equal(c.t, http.StatusOK, status, got)
}

// mapping creates an event source mapping and returns its answer.
func (c *client) mapping(body obj) obj {
	c.t.Helper()

	return c.ok(http.StatusAccepted, http.MethodPost, strings.TrimSuffix(mappingsPath, "/"), body)
}

// waitState waits until the mapping uuid reports state.
func (c *client) waitState(uuid, state string) {
	c.t.Helper()

	require.Eventually(c.t, func() bool {
		_, got := c.call(http.MethodGet, mappingsPath+uuid, nil)

		return got["State"] == state
	}, pollWait, pollTick, "mapping %s never turned %s", uuid, state)
}

// invokedWith waits until a line the function fn logged holds every one of
// parts.
func (c *client) invokedWith(parts ...string) {
	c.t.Helper()

	require.Eventually(c.t, func() bool {
		for _, line := range c.logLines(mappedFunction) {
			if containsAll(line, parts) {
				return true
			}
		}

		return false
	}, pollWait, pollTick, "the function was never invoked with %v", parts)
}

func containsAll(s string, parts []string) bool {
	for _, part := range parts {
		if !strings.Contains(s, part) {
			return false
		}
	}

	return true
}

// counts is how many messages the queue holds visible and in flight.
func (c *client) counts(queueURL string) (int, int) {
	c.t.Helper()

	status, got := c.aws("sqs", "AmazonSQS.GetQueueAttributes", obj{
		fieldQueueURL: queueURL, "AttributeNames": []string{"All"},
	})
	require.Equal(c.t, http.StatusOK, status, got)

	attrs := member(c.t, got, "Attributes")
	visible, _ := attrs["ApproximateNumberOfMessages"].(string)
	inFlight, _ := attrs["ApproximateNumberOfMessagesNotVisible"].(string)

	v, _ := strconv.Atoi(visible)
	f, _ := strconv.Atoi(inFlight)

	return v, f
}

// drained waits until the queue holds no message.
func (c *client) drained(queueURL string) {
	c.t.Helper()

	require.Eventually(c.t, func() bool {
		visible, inFlight := c.counts(queueURL)

		return visible == 0 && inFlight == 0
	}, pollWait, pollTick, "the queue never emptied")
}

// mapFunction maps the function the tests map to source with the members of
// extra, and returns the mapping's answer once the mapping is Enabled.
func (c *client) mapFunction(source string, extra obj) obj {
	c.t.Helper()

	body := obj{fieldFunctionName: mappedFunction, fieldEventSourceARN: source}
	maps.Copy(body, extra)

	created := c.mapping(body)
	uuid, _ := created["UUID"].(string)
	c.waitState(uuid, "Enabled")

	return created
}

// TestMappingLifecycle: a mapping is created Creating and turns Enabled
// once its poller runs, is listed, disabled through Disabling, enabled again
// and deleted, after which it is gone. Its poller runs only while it is
// enabled.
func TestMappingLifecycle(t *testing.T) {
	p, c := newMapper(t, newFakeEngine())

	_, present := c.queue("present")

	c.fail(http.StatusBadRequest, http.MethodPost, strings.TrimSuffix(mappingsPath, "/"),
		obj{fieldFunctionName: mappedFunction, fieldEventSourceARN: strings.Replace(present, "present", "absent", 1)},
		"InvalidParameterValueException", "Error occurred while ReceiveMessage. SQS Error Code: "+
			"AWS.SimpleQueueService.NonExistentQueue. SQS Error Message: The specified queue does not exist.")

	created := c.mapping(obj{fieldFunctionName: mappedFunction, fieldEventSourceARN: present, fieldBatchSize: 5})
	uuid, _ := created["UUID"].(string)
	assert.Equal(t, "Creating", created["State"])
	assert.Equal(t, "USER_INITIATED", created["StateTransitionReason"])
	assert.InDelta(t, 5, created["BatchSize"], 0)
	assert.Equal(t, arnPrefix+mappedFunction, created["FunctionArn"])

	c.waitState(uuid, "Enabled")
	assert.Equal(t, 1, lambda.LivePollers(p))

	c.fail(http.StatusConflict, http.MethodPost, strings.TrimSuffix(mappingsPath, "/"),
		obj{fieldFunctionName: mappedFunction, fieldEventSourceARN: present}, "ResourceConflictException",
		`An event source mapping with SQS arn (" `+present+` ") and function (" fn ") already exists. `+
			"Please update or delete the existing mapping with UUID "+uuid)

	listed := c.ok(http.StatusOK, http.MethodGet, strings.TrimSuffix(mappingsPath, "/"), nil)
	require.Len(t, listed["EventSourceMappings"], 1)

	disabled := c.ok(http.StatusAccepted, http.MethodPut, mappingsPath+uuid, obj{fieldEnabled: false})
	assert.Equal(t, "Disabling", disabled["State"])
	c.waitState(uuid, "Disabled")
	require.Eventually(t, func() bool { return lambda.LivePollers(p) == 0 }, pollWait, pollTick,
		"a disabled mapping keeps no poller")

	enabled := c.ok(http.StatusAccepted, http.MethodPut, mappingsPath+uuid, obj{fieldEnabled: true})
	assert.Equal(t, "Enabling", enabled["State"])
	c.waitState(uuid, "Enabled")

	deleted := c.ok(http.StatusAccepted, http.MethodDelete, mappingsPath+uuid, nil)
	assert.Equal(t, "Deleting", deleted["State"])

	c.fail(http.StatusNotFound, http.MethodGet, mappingsPath+uuid, nil,
		"ResourceNotFoundException", "The resource you requested does not exist.")
	require.Eventually(t, func() bool { return lambda.LivePollers(p) == 0 }, pollWait, pollTick,
		"a deleted mapping keeps no poller")
}

// TestMappingTags: a mapping's ARN takes tags as a function's does.
func TestMappingTags(t *testing.T) {
	_, c := newMapper(t, newFakeEngine())

	_, arn := c.queue("tagged")
	created := c.mapFunction(arn, obj{"Tags": obj{"a": "1"}})
	mappingARN, _ := created["EventSourceMappingArn"].(string)
	uuid, _ := created["UUID"].(string)

	tagsPath := "/2017-03-31/tags/" + url.PathEscape(mappingARN)
	c.ok(http.StatusNoContent, http.MethodPost, tagsPath, obj{"Tags": obj{"b": "2"}})

	got := c.ok(http.StatusOK, http.MethodGet, tagsPath, nil)
	assert.Equal(t, obj{"a": "1", "b": "2"}, got["Tags"])

	gone := strings.Replace(mappingARN, uuid, "00000000-0000-0000-0000-000000000000", 1)
	c.fail(http.StatusNotFound, http.MethodGet, "/2017-03-31/tags/"+url.PathEscape(gone), nil,
		"ResourceNotFoundException", "Event source mapping not found: "+gone)
}

// TestSQSMapping: a message sent to a mapped queue is handed to the function
// and deleted, and a batch the function fails stays in the queue.
func TestSQSMapping(t *testing.T) {
	_, c := newMapper(t, newFakeEngine())

	queueURL, arn := c.queue("work")
	c.mapFunction(arn, nil)

	c.send(queueURL, `{"greeting": "hello"}`)
	c.invokedWith(`"eventSource":"aws:sqs"`, `\"greeting\": \"hello\"`, `"eventSourceARN":"`+arn+`"`)
	c.drained(queueURL)

	c.send(queueURL, "fail")
	c.invokedWith(`"body":"fail"`)

	visible, inFlight := c.counts(queueURL)
	assert.Equal(t, 1, visible+inFlight, "a failed batch stays in the queue")
}

// TestSQSMappingFilter: a message no filter matches is deleted without an
// invocation.
func TestSQSMappingFilter(t *testing.T) {
	_, c := newMapper(t, newFakeEngine())

	queueURL, arn := c.queue("filtered")
	c.mapFunction(arn, obj{fieldFilterCriteria: keepFilter()})

	c.send(queueURL, `{"keep": false, "n": 1}`)
	c.send(queueURL, `{"keep": true, "n": 2}`)
	c.invokedWith(`\"n\": 2`)
	c.drained(queueURL)

	for _, line := range c.logLines(mappedFunction) {
		assert.NotContains(t, line, `\"n\": 1`, "the filtered message never reaches the function")
	}
}

// keepFilter is the FilterCriteria of a mapping that takes the messages whose
// body has keep set to true.
func keepFilter() obj {
	return obj{fieldFilters: []obj{{"Pattern": `{"body": {"keep": [true]}}`}}}
}

// streamTable creates the table streamedTable, keyed by id, with a stream of
// new and old images, and returns the stream's ARN.
func (c *client) streamTable() string {
	c.t.Helper()

	status, table := c.aws("dynamodb", "DynamoDB_20120810.CreateTable", obj{
		fieldTableName:         streamedTable,
		"KeySchema":            []obj{{fieldAttributeName: "id", "KeyType": "HASH"}},
		"AttributeDefinitions": []obj{{fieldAttributeName: "id", "AttributeType": "S"}},
		"BillingMode":          "PAY_PER_REQUEST",
		"StreamSpecification":  obj{"StreamEnabled": true, "StreamViewType": "NEW_AND_OLD_IMAGES"},
	})
	require.Equal(c.t, http.StatusOK, status, table)

	streamARN, _ := member(c.t, table, "TableDescription")["LatestStreamArn"].(string)

	return streamARN
}

// TestDynamoDBStreamMapping: a put on a table whose stream is mapped invokes
// the function with the record.
func TestDynamoDBStreamMapping(t *testing.T) {
	_, c := newMapper(t, newFakeEngine())

	streamARN := c.streamTable()

	c.fail(http.StatusBadRequest, http.MethodPost, strings.TrimSuffix(mappingsPath, "/"),
		obj{fieldFunctionName: mappedFunction, fieldEventSourceARN: streamARN + "x", fieldStartingPosition: "LATEST"},
		"InvalidParameterValueException", "Stream not found: "+streamARN+"x")

	c.mapFunction(streamARN, obj{fieldStartingPosition: "TRIM_HORIZON"})

	status, put := c.aws("dynamodb", "DynamoDB_20120810.PutItem", obj{
		fieldTableName: streamedTable, "Item": obj{"id": obj{"S": "first"}},
	})
	require.Equal(t, http.StatusOK, status, put)

	c.invokedWith(`"eventName":"INSERT"`, `"eventSource":"aws:dynamodb"`, `"first"`)
}

// TestMappingPollersStop: Reset stops the pollers of the mappings it drops,
// and Close stops every poller and waits for it.
func TestMappingPollersStop(t *testing.T) {
	p, c := newMapper(t, newFakeEngine())

	_, first := c.queue("first")
	c.mapFunction(first, nil)
	require.Equal(t, 1, lambda.LivePollers(p))

	p.Reset("", "")
	require.Eventually(t, func() bool { return lambda.LivePollers(p) == 0 }, pollWait, pollTick,
		"a reset mapping keeps no poller")

	c.create(mappedFunction, zipOf(t, "x"), nil)
	c.active(mappedFunction)

	_, second := c.queue("second")
	c.mapFunction(second, nil)
	require.Equal(t, 1, lambda.LivePollers(p))

	p.Close(context.Background())
	assert.Equal(t, 0, lambda.LivePollers(p), "Close waits for every poller")
}

// TestMappingOutlivesItsFunction: a mapping whose function is deleted keeps
// polling, as LocalStack's does, and a batch no function took stays in the
// queue.
func TestMappingOutlivesItsFunction(t *testing.T) {
	p, c := newMapper(t, newFakeEngine())

	queueURL, arn := c.queue("orphaned")
	c.mapFunction(arn, nil)

	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/"+mappedFunction, nil)
	c.send(queueURL, "kept")

	require.Eventually(t, func() bool {
		_, inFlight := c.counts(queueURL)

		return inFlight == 1
	}, pollWait, pollTick, "the poller never received the message")

	assert.Equal(t, 1, lambda.LivePollers(p))
}

// TestUpdateMappingConcurrently: updates of one mapping that run at once,
// each giving another member, all keep theirs.
func TestUpdateMappingConcurrently(t *testing.T) {
	_, c := newMapper(t, newFakeEngine())

	_, arn := c.queue("updated")
	uuid, _ := c.mapFunction(arn, nil)["UUID"].(string)

	updates := []obj{
		{fieldBatchSize: 7},
		{"MaximumBatchingWindowInSeconds": 3},
		{"FunctionResponseTypes": []string{"ReportBatchItemFailures"}},
		{"FilterCriteria": obj{fieldFilters: []obj{{"Pattern": `{"body": {"keep": [true]}}`}}}},
		{"ScalingConfig": obj{"MaximumConcurrency": 5}},
	}

	start := make(chan struct{})

	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		statuses []int
	)

	for _, update := range updates {
		wg.Go(func() {
			<-start

			status, _ := c.call(http.MethodPut, mappingsPath+uuid, update)

			mu.Lock()
			statuses = append(statuses, status)
			mu.Unlock()
		})
	}

	close(start)
	wg.Wait()

	for _, status := range statuses {
		require.Equal(t, http.StatusAccepted, status)
	}

	got := c.ok(http.StatusOK, http.MethodGet, mappingsPath+uuid, nil)
	assert.InDelta(t, 7, got["BatchSize"], 0)
	assert.InDelta(t, 3, got["MaximumBatchingWindowInSeconds"], 0)
	assert.Equal(t, []any{"ReportBatchItemFailures"}, got["FunctionResponseTypes"])
	assert.Contains(t, got, "FilterCriteria")
	assert.Equal(t, obj{"MaximumConcurrency": float64(5)}, got["ScalingConfig"])
}

// TestDisableMidBatch: a batch the function is handling when its mapping is
// disabled is finished and deleted, as LocalStack's poller finishes the batch
// it took.
func TestDisableMidBatch(t *testing.T) {
	fake := newFakeEngine()
	_, c := newMapper(t, fake)

	queueURL, arn := c.queue("interrupted")
	uuid, _ := c.mapFunction(arn, nil)["UUID"].(string)

	hold := make(chan struct{})

	fake.mu.Lock()
	fake.hold = hold
	fake.mu.Unlock()

	c.send(queueURL, `{"n": 1}`)

	select {
	case <-fake.started:
	case <-time.After(pollWait):
		t.Fatal("the batch never reached the function")
	}

	c.ok(http.StatusAccepted, http.MethodPut, mappingsPath+uuid, obj{fieldEnabled: false})
	close(hold)

	c.invokedWith(`\"n\": 1`)
	c.drained(queueURL)
}
