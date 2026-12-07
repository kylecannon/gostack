package lambda_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	invocationType = "X-Amz-Invocation-Type"
	eventType      = "Event"
	failingPayload = `{"fail": 1}`
	traceHeader    = "X-Amzn-Trace-Id"
	topicPrefix    = "arn:aws:sns:us-east-1:000000000000:"

	fieldDeadLetterConfig = "DeadLetterConfig"
	fieldEnvironment      = "Environment"
	fieldVariables        = "Variables"
	fieldBatchSize        = "BatchSize"
	fieldEnabled          = "Enabled"
	fieldTargetARN        = "TargetArn"
)

// sns sends an SNS query call and fails the test unless it answers 200.
func (c *client) sns(action string, params url.Values) {
	c.t.Helper()

	params.Set("Action", action)
	params.Set("Version", "2010-03-31")

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, c.url+"/",
		strings.NewReader(params.Encode()))
	require.NoError(c.t, err)

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/sns/aws4_request, "+
		"SignedHeaders=host, Signature=x")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)

	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(resp.Body)
	require.Equal(c.t, http.StatusOK, resp.StatusCode, string(body))
}

// tries is how many lines the mapped function logged that hold marker.
func (c *client) tries(marker string) int {
	c.t.Helper()

	n := 0

	for _, line := range c.logLines(mappedFunction) {
		if strings.Contains(line, marker) {
			n++
		}
	}

	return n
}

// deadLetterTo makes target the mapped function's dead-letter queue and
// turns off its retries.
func (c *client) deadLetterTo(target string) {
	c.t.Helper()

	c.ok(http.StatusOK, http.MethodPut, functionsPath+"/"+mappedFunction+"/configuration",
		obj{fieldDeadLetterConfig: obj{fieldTargetARN: target}})
	c.active(mappedFunction)
	c.ok(http.StatusOK, http.MethodPut, invokeConfigPath, obj{fieldMaxRetries: 0})
}

// empty asserts the queue holds no message.
func (c *client) empty(queueURL, why string) {
	c.t.Helper()

	visible, inFlight := c.counts(queueURL)
	assert.Equal(c.t, 0, visible+inFlight, why)
}

// TestAsyncInvokeDeadLetterTopic: a failed Event invocation published to a
// dead-letter topic carries the attributes LocalStack sets, as one sent to a
// queue does.
func TestAsyncInvokeDeadLetterTopic(t *testing.T) {
	_, c := newMapper(t, newFakeEngine())

	queueURL, queueARN := c.queue("topic-reader")
	topicARN := topicPrefix + "dead"

	c.sns("CreateTopic", url.Values{fieldName: {"dead"}})
	c.sns("Subscribe", url.Values{"TopicArn": {topicARN}, "Protocol": {"sqs"}, "Endpoint": {queueARN}})
	c.deadLetterTo(topicARN)

	got := c.invoke(mappedFunction, failingPayload, invocationType, eventType)
	require.Equal(t, http.StatusAccepted, got.status, got.body)

	body, _ := c.received(queueURL)
	envelope := record(t, body)
	assert.Equal(t, failingPayload, envelope["Message"])

	attributes, _ := envelope["MessageAttributes"].(obj)
	assert.Equal(t, obj{"Type": "Number", "Value": "200"}, attributes["ErrorCode"])
	assert.Equal(t, obj{"Type": "String", "Value": "boom"}, attributes["ErrorMessage"])
	assert.Contains(t, attributes, "RequestID")
}

// TestAsyncRetryDroppedWithItsFunction: a retry waiting on its timer is
// dropped once the function it was queued for is deleted or reset, and never
// runs on a function created again under the same name.
func TestAsyncRetryDroppedWithItsFunction(t *testing.T) {
	for _, tc := range []struct {
		name string
		drop func(p *lambda.Provider, c *client)
	}{
		{"deleted", func(_ *lambda.Provider, c *client) {
			c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/"+mappedFunction, nil)
		}},
		{"reset", func(p *lambda.Provider, _ *client) { p.Reset("", "") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, c := newMapperWith(t, newFakeEngine(), time.Hour)

			got := c.invoke(mappedFunction, failingPayload, invocationType, eventType)
			require.Equal(t, http.StatusAccepted, got.status, got.body)
			require.Eventually(t, func() bool { return c.tries(`"fail"`) == 1 }, pollWait, pollTick,
				"the first try never ran")
			lambda.WaitWork(p)

			tc.drop(p, c)
			c.create(mappedFunction, zipOf(t, "x"), nil)
			c.active(mappedFunction)

			lambda.FireRetries(p)
			lambda.WaitWork(p)

			assert.Equal(t, 1, c.tries(`"fail"`), "the retry ran on the function created again")
		})
	}
}

// rootOf is the Root field of a trace header.
func rootOf(header string) string {
	for part := range strings.SplitSeq(header, ";") {
		if root, ok := strings.CutPrefix(part, "Root="); ok {
			return root
		}
	}

	return ""
}

// TestAsyncRetryKeepsTraceRoot: an Event invocation sent with no trace
// header keeps the Root it was queued with on every try, as LocalStack's
// TraceContextParser gives it one before the event is queued.
func TestAsyncRetryKeepsTraceRoot(t *testing.T) {
	fake := newFakeEngine()
	p, c := newMapper(t, fake)

	c.ok(http.StatusOK, http.MethodPut, invokeConfigPath, obj{fieldMaxRetries: 1})

	got := c.invoke(mappedFunction, failingPayload, invocationType, eventType)
	require.Equal(t, http.StatusAccepted, got.status, got.body)
	require.Eventually(t, func() bool { return len(fake.tracesOf()) == 2 }, pollWait, pollTick,
		"the invocation never ran twice")
	lambda.WaitWork(p)

	traces := fake.tracesOf()
	require.NotEmpty(t, rootOf(traces[0]), traces[0])
	assert.Equal(t, rootOf(traces[0]), rootOf(traces[1]), "a retry runs under the Root its first try had")
}

// publish changes the mapped function's description to description and
// publishes it as its next version.
func (c *client) publish(description string) {
	c.t.Helper()

	c.ok(http.StatusOK, http.MethodPut, functionsPath+"/"+mappedFunction+"/configuration",
		obj{"Description": description})
	c.active(mappedFunction)
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/"+mappedFunction+"/versions", nil)
}

// TestAsyncRetryKeepsWeightedVersion: every try of an Event invocation of a
// weighted alias runs on the version its first try was routed to.
func TestAsyncRetryKeepsWeightedVersion(t *testing.T) {
	fake := newFakeEngine()
	p, c := newMapper(t, fake)

	c.publish("one")
	c.publish("two")
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/"+mappedFunction+"/aliases", obj{
		fieldName: aliasLive, "FunctionVersion": "1",
		"RoutingConfig": obj{"AdditionalVersionWeights": obj{"2": 0.5}},
	})

	const events, tries = 8, 3

	for i := range events {
		root := fmt.Sprintf("1-00000000-%024d", i)
		got := c.invoke(mappedFunction+":live", failingPayload, invocationType, eventType, traceHeader, "Root="+root)
		require.Equal(t, http.StatusAccepted, got.status, got.body)
	}

	total := func() int {
		n := 0
		for _, traces := range fake.tracesByVersion() {
			n += len(traces)
		}

		return n
	}

	require.Eventually(t, func() bool { return total() == events*tries }, pollWait, pollTick,
		"the invocations never ran out of retries")
	lambda.WaitWork(p)

	ranOn := map[string]map[string]bool{}

	for version, traces := range fake.tracesByVersion() {
		for _, trace := range traces {
			root := rootOf(trace)
			if ranOn[root] == nil {
				ranOn[root] = map[string]bool{}
			}

			ranOn[root][version] = true
		}
	}

	for root, versions := range ranOn {
		assert.Len(t, versions, 1, "the tries of %s ran on versions %v", root, versions)
	}
}

// TestAsyncInvokeConfigOfExecutedVersion: an Event invocation of an alias
// reads the configuration of the version it runs, as LocalStack's event
// manager reads it by the version's qualifier, and not the alias's.
func TestAsyncInvokeConfigOfExecutedVersion(t *testing.T) {
	p, c := newMapper(t, newFakeEngine())

	aliasURL, aliasARN := c.queue("alias-failures")
	versionURL, versionARN := c.queue("version-failures")

	c.publish("one")
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/"+mappedFunction+"/aliases",
		obj{fieldName: aliasLive, "FunctionVersion": "1"})

	for qualifier, target := range map[string]string{"live": aliasARN, "1": versionARN} {
		c.ok(http.StatusOK, http.MethodPut, invokeConfigPath+"?Qualifier="+qualifier, obj{
			fieldMaxRetries: 0, fieldDestinationConfig: obj{fieldOnFailure: obj{fieldDestination: target}},
		})
	}

	got := c.invoke(mappedFunction+":live", failingPayload, invocationType, eventType)
	require.Equal(t, http.StatusAccepted, got.status, got.body)

	body, _ := c.received(versionURL)
	requestContext, _ := record(t, body)["requestContext"].(obj)
	assert.Equal(t, arnPrefix+mappedFunction+":1", requestContext["functionArn"])

	lambda.WaitWork(p)
	c.empty(aliasURL, "the alias's configuration is not read")
}

// TestAsyncSystemErrorAgesOut: an event whose runtime could not start until
// it aged out reaches neither its on-failure destination nor the dead-letter
// queue: LocalStack's json.loads of the missing response raises before
// either is sent.
func TestAsyncSystemErrorAgesOut(t *testing.T) {
	fake := newFakeEngine()
	fake.failCreates = 1

	p, c := newMapperWith(t, fake, 7*time.Hour)

	dlqURL, dlqARN := c.queue("aged-dead")
	failureURL, failureARN := c.queue("aged-failures")

	c.deadLetterTo(dlqARN)
	c.ok(http.StatusOK, http.MethodPut, invokeConfigPath,
		obj{fieldDestinationConfig: obj{fieldOnFailure: obj{fieldDestination: failureARN}}})

	got := c.invoke(mappedFunction, `{"n": 1}`, invocationType, eventType)
	require.Equal(t, http.StatusAccepted, got.status, got.body)
	require.Eventually(t, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()

		return fake.failCreates == 0
	}, pollWait, pollTick, "the invocation never tried to start its runtime")
	lambda.WaitWork(p)

	c.empty(dlqURL, "an aged-out event without a response is not sent to the dead-letter queue")
	c.empty(failureURL, "an aged-out event without a response is not sent to its destination")
	assert.Zero(t, c.tries(`"n"`), "the function never ran")
}
