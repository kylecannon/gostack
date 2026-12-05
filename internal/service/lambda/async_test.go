package lambda_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	invokeConfigPath       = "/2019-09-25/functions/" + mappedFunction + "/event-invoke-config"
	fieldMaxRetries        = "MaximumRetryAttempts"
	fieldDestinationConfig = "DestinationConfig"
	fieldDestination       = "Destination"
	latestVersion          = "$LATEST"
	fieldOnFailure         = "OnFailure"
	fieldOnSuccess         = "OnSuccess"
)

// received waits for one message in the queue and returns its body and
// message attributes.
func (c *client) received(queueURL string) (string, obj) {
	c.t.Helper()

	var message obj

	require.Eventually(c.t, func() bool {
		status, got := c.aws("sqs", "AmazonSQS.ReceiveMessage", obj{
			fieldQueueURL: queueURL, "MessageAttributeNames": []string{"All"},
		})
		require.Equal(c.t, http.StatusOK, status, got)

		messages, _ := got["Messages"].([]any)
		if len(messages) == 0 {
			return false
		}

		message, _ = messages[0].(obj)

		return true
	}, pollWait, pollTick, "no message reached the queue")

	body, _ := message["Body"].(string)
	attributes, _ := message["MessageAttributes"].(obj)

	return body, attributes
}

// record decodes an invocation record a destination received.
func record(t *testing.T, body string) obj {
	t.Helper()

	got := obj{}
	require.NoError(t, json.Unmarshal([]byte(body), &got), body)

	return got
}

// TestAsyncInvokeDestinations: an Event invocation that succeeds sends its
// record to the on-success destination; one that fails is tried again as
// MaximumRetryAttempts says, then its record goes to the on-failure
// destination.
func TestAsyncInvokeDestinations(t *testing.T) {
	_, c := newMapper(t, newFakeEngine())

	successURL, successARN := c.queue("success")
	failureURL, failureARN := c.queue("failure")

	c.ok(http.StatusOK, http.MethodPut, invokeConfigPath, obj{
		fieldMaxRetries: 1,
		fieldDestinationConfig: obj{
			fieldOnSuccess: obj{fieldDestination: successARN}, fieldOnFailure: obj{fieldDestination: failureARN},
		},
	})

	got := c.invoke(mappedFunction, `{"n": 1}`, "X-Amz-Invocation-Type", "Event")
	require.Equal(t, http.StatusAccepted, got.status, got.body)

	body, _ := c.received(successURL)
	assert.NotContains(t, body, ", ", "a queue gets the record as compact JSON")

	success := record(t, body)
	successContext, _ := success["requestContext"].(obj)
	requestID := successContext["requestId"]
	assert.Equal(t, obj{"n": float64(1)}, success["requestPayload"])
	assert.Regexp(t, `^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`, success["timestamp"],
		"timestamp_millis writes a date to the millisecond")
	assert.Equal(t, obj{
		"requestId": requestID, "functionArn": arnPrefix + mappedFunction + ":$LATEST",
		"condition": "Success", "approximateInvokeCount": float64(1),
	}, success["requestContext"])
	assert.Equal(t, obj{"statusCode": float64(200), "executedVersion": latestVersion}, success["responseContext"])

	got = c.invoke(mappedFunction, `{"fail": 2}`, "X-Amz-Invocation-Type", "Event")
	require.Equal(t, http.StatusAccepted, got.status, got.body)

	body, _ = c.received(failureURL)
	failure := record(t, body)
	requestContext, _ := failure["requestContext"].(obj)
	assert.Equal(t, "RetriesExhausted", requestContext["condition"])
	assert.InDelta(t, 2, requestContext["approximateInvokeCount"], 0)
	assert.Equal(t, obj{"statusCode": float64(200), "executedVersion": latestVersion, "functionError": "Unhandled"},
		failure["responseContext"])

	tries := 0

	for _, line := range c.logLines(mappedFunction) {
		if strings.Contains(line, `"fail"`) {
			tries++
		}
	}

	assert.Equal(t, 2, tries, "one try and one retry")
}

// TestAsyncInvokeDeadLetterQueue: an Event invocation whose retries run out
// goes to the version's dead-letter queue with the attributes LocalStack
// sets.
func TestAsyncInvokeDeadLetterQueue(t *testing.T) {
	_, c := newMapper(t, newFakeEngine())

	dlqURL, dlqARN := c.queue("dead")

	c.ok(http.StatusOK, http.MethodPut, functionsPath+"/"+mappedFunction+"/configuration",
		obj{fieldDeadLetterConfig: obj{fieldTargetARN: dlqARN}})
	c.active(mappedFunction)
	c.ok(http.StatusOK, http.MethodPut, invokeConfigPath, obj{fieldMaxRetries: 0})

	got := c.invoke(mappedFunction, `{"fail": 1}`, "X-Amz-Invocation-Type", "Event")
	require.Equal(t, http.StatusAccepted, got.status, got.body)

	body, attributes := c.received(dlqURL)
	assert.JSONEq(t, `{"fail": 1}`, body)
	assert.Equal(t, `{"fail": 1}`, body, "the event as json.dumps writes it")

	code, _ := attributes["ErrorCode"].(obj)
	assert.Equal(t, obj{"DataType": "Number", "StringValue": "200"}, code)
	assert.Contains(t, attributes, "RequestID")
	assert.Contains(t, attributes, "ErrorMessage")
}

// TestEventInvokeConfigLifecycle: a configuration is put, updated, read,
// listed and deleted, and Update keeps what it is not given.
func TestEventInvokeConfigLifecycle(t *testing.T) {
	_, c := newMapper(t, newFakeEngine())

	c.fail(http.StatusBadRequest, http.MethodPut, invokeConfigPath, obj{},
		"InvalidParameterValueException", "You must specify at least one of error handling or destination setting.")
	c.fail(http.StatusNotFound, http.MethodGet, invokeConfigPath, nil, "ResourceNotFoundException",
		"The function "+arnPrefix+mappedFunction+":$LATEST doesn't have an EventInvokeConfig")

	put := c.ok(http.StatusOK, http.MethodPut, invokeConfigPath,
		obj{fieldMaxRetries: 2, "MaximumEventAgeInSeconds": 60})
	assert.Equal(t, arnPrefix+mappedFunction+":$LATEST", put["FunctionArn"])
	assert.Equal(t, obj{fieldOnSuccess: obj{}, fieldOnFailure: obj{}}, put[fieldDestinationConfig])

	updated := c.ok(http.StatusOK, http.MethodPost, invokeConfigPath, obj{fieldMaxRetries: 0})
	assert.InDelta(t, 0, updated[fieldMaxRetries], 0)
	assert.InDelta(t, 60, updated["MaximumEventAgeInSeconds"], 0)

	replaced := c.ok(http.StatusOK, http.MethodPut, invokeConfigPath, obj{fieldMaxRetries: 1})
	assert.NotContains(t, replaced, "MaximumEventAgeInSeconds", "Put replaces the whole configuration")

	c.fail(http.StatusBadRequest, http.MethodPut, invokeConfigPath,
		obj{fieldDestinationConfig: obj{fieldOnSuccess: obj{fieldDestination: arnPrefix + mappedFunction}}},
		"InvalidParameterValueException", "You can't specify the function as a destination for itself.")

	listed := c.ok(http.StatusOK, http.MethodGet, invokeConfigPath+"/list", nil)
	require.Len(t, listed["FunctionEventInvokeConfigs"], 1)

	c.ok(http.StatusNoContent, http.MethodDelete, invokeConfigPath, nil)
	c.fail(http.StatusNotFound, http.MethodDelete, invokeConfigPath, nil, "ResourceNotFoundException",
		"The function "+arnPrefix+mappedFunction+":$LATEST doesn't have an EventInvokeConfig")
}

// TestCloseDropsPendingRetries: Close returns at once with a retry waiting on
// its timer, and the retry never runs.
func TestCloseDropsPendingRetries(t *testing.T) {
	p, c := newMapperWith(t, newFakeEngine(), time.Hour)

	got := c.invoke(mappedFunction, `{"fail": 1}`, "X-Amz-Invocation-Type", "Event")
	require.Equal(t, http.StatusAccepted, got.status, got.body)

	tries := func() int {
		n := 0

		for _, line := range c.logLines(mappedFunction) {
			if strings.Contains(line, `"fail"`) {
				n++
			}
		}

		return n
	}

	require.Eventually(t, func() bool { return tries() == 1 }, pollWait, pollTick, "the first try never ran")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	started := time.Now()

	p.Close(ctx)
	require.NoError(t, ctx.Err(), "Close waited for the pending retry")
	assert.Less(t, time.Since(started), 5*time.Second)
	assert.Equal(t, 1, tries(), "the retry ran after Close")
}

// TestReservedConcurrency: a reservation is put, read and removed, and an
// Event invocation of a function that reserved none fails at once, with no
// response in its record and nothing in its dead-letter queue.
func TestReservedConcurrency(t *testing.T) {
	p, c := newMapper(t, newFakeEngine())

	concurrencyPath := "/2017-10-31/functions/" + mappedFunction + "/concurrency"
	getPath := "/2019-09-30/functions/" + mappedFunction + "/concurrency"

	assert.Equal(t, obj{}, c.ok(http.StatusOK, http.MethodGet, getPath, nil))
	c.fail(http.StatusBadRequest, http.MethodPut, concurrencyPath, obj{"ReservedConcurrentExecutions": 901},
		"InvalidParameterValueException", "Specified ReservedConcurrentExecutions for function decreases "+
			"account's UnreservedConcurrentExecution below its minimum value of [100].")

	put := c.ok(http.StatusOK, http.MethodPut, concurrencyPath, obj{"ReservedConcurrentExecutions": 0})
	assert.InDelta(t, 0, put["ReservedConcurrentExecutions"], 0)

	failureURL, failureARN := c.queue("zero")
	c.ok(http.StatusOK, http.MethodPut, invokeConfigPath,
		obj{fieldDestinationConfig: obj{fieldOnFailure: obj{fieldDestination: failureARN}}})

	dlqURL, dlqARN := c.queue("zero-dead")
	c.ok(http.StatusOK, http.MethodPut, functionsPath+"/"+mappedFunction+"/configuration",
		obj{fieldDeadLetterConfig: obj{fieldTargetARN: dlqARN}})
	c.active(mappedFunction)

	got := c.invoke(mappedFunction, `{"n": 1}`, "X-Amz-Invocation-Type", "Event")
	require.Equal(t, http.StatusAccepted, got.status, got.body)

	body, _ := c.received(failureURL)
	failure := record(t, body)
	requestContext, _ := failure["requestContext"].(obj)
	assert.Equal(t, "ZeroReservedConcurrency", requestContext["condition"])
	assert.InDelta(t, 0, requestContext["approximateInvokeCount"], 0)
	assert.NotContains(t, failure, "responseContext")
	assert.Empty(t, c.logLines(mappedFunction), "the function never ran")

	// LocalStack's json.loads of the missing response raises before the
	// dead-letter message is written.
	lambda.WaitWork(p)
	c.empty(dlqURL, "a function that reserved no concurrency sends nothing to its dead-letter queue")

	c.ok(http.StatusNoContent, http.MethodDelete, concurrencyPath, nil)
	assert.Equal(t, obj{}, c.ok(http.StatusOK, http.MethodGet, getPath, nil))
}
