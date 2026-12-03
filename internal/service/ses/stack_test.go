package ses_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/ses"
	"github.com/kylecannon/gostack/internal/service/sns"
	"github.com/kylecannon/gostack/internal/service/sqs"
	"github.com/stretchr/testify/require"
)

const (
	testAccount = "000000000000"
	testRegion  = "us-east-1"
	listenAny   = "0.0.0.0:4566"
	waitFor     = 10 * time.Second
	pollEvery   = 10 * time.Millisecond

	sender    = "sender@example.com"
	recipient = "recipient@example.com"

	paramVersion = "Version"
)

// stack is SES, SNS and SQS behind one gateway, each calling the others
// through it, as in the process.
type stack struct {
	t      *testing.T
	server *httptest.Server
	ses    *ses.Provider
}

func newStack(t *testing.T) *stack {
	t.Helper()

	mail := ses.New()
	topics := sns.New(nil, nil)
	queues := sqs.New(func() sqs.Settings { return sqs.Settings{} }, func(string) {})

	t.Cleanup(queues.Close)

	g, err := gateway.New(func() gateway.Settings { return gateway.Settings{Listen: []string{listenAny}} },
		[]service.Registration{mail.Registration(), topics.Registration(), queues.Registration()},
		topics.MountProtocol, nil)
	require.NoError(t, err)

	mail.Registration().Bind(g.Handler())
	topics.Bind(g.Handler())

	server := httptest.NewServer(g.Handler())
	t.Cleanup(server.Close)
	t.Cleanup(func() { topics.Close(context.WithoutCancel(t.Context())) })

	return &stack{t: t, server: server, ses: mail}
}

// reply is an answer of the gateway.
type reply struct {
	status int
	body   string
}

// field is the text of the first <name> element of the answer.
func (r reply) field(name string) string {
	_, rest, ok := strings.Cut(r.body, "<"+name+">")
	if !ok {
		return ""
	}

	value, _, _ := strings.Cut(rest, "</"+name+">")

	return value
}

// query makes a query call of svc as the test account.
func (s *stack) query(svc, action, version string, params ...string) reply {
	s.t.Helper()

	form := url.Values{"Action": {action}, paramVersion: {version}}
	for i := 0; i+1 < len(params); i += 2 {
		form.Add(params[i], params[i+1])
	}

	req, err := http.NewRequestWithContext(s.t.Context(), http.MethodPost, s.server.URL+"/",
		strings.NewReader(form.Encode()))
	require.NoError(s.t, err)

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+testAccount+"/20250101/"+testRegion+"/"+svc+
		"/aws4_request, SignedHeaders=host, Signature=0")

	return s.do(req)
}

func (s *stack) do(req *http.Request) reply {
	s.t.Helper()

	resp, err := s.server.Client().Do(req)
	require.NoError(s.t, err)

	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(resp.Body)
	require.NoError(s.t, err)

	return reply{status: resp.StatusCode, body: string(data)}
}

// sesOK makes an SES call and requires a 200.
func (s *stack) sesOK(action string, params ...string) reply {
	s.t.Helper()

	r := s.query("ses", action, "2010-12-01", params...)
	require.Equal(s.t, http.StatusOK, r.status, r.body)

	return r
}

// sesErr makes an SES call and requires the error code.
func (s *stack) sesErr(code, action string, params ...string) reply {
	s.t.Helper()

	r := s.query("ses", action, "2010-12-01", params...)
	require.Equal(s.t, http.StatusBadRequest, r.status, r.body)
	require.Equal(s.t, code, r.field("Code"), r.body)

	return r
}

func (s *stack) snsOK(action string, params ...string) reply {
	s.t.Helper()

	r := s.query("sns", action, "2010-03-31", params...)
	require.Equal(s.t, http.StatusOK, r.status, r.body)

	return r
}

// sqsCall makes a json SQS call and returns the decoded answer.
func (s *stack) sqsCall(operation string, params map[string]any) map[string]any {
	s.t.Helper()

	encoded, err := json.Marshal(params)
	require.NoError(s.t, err)

	req, err := http.NewRequestWithContext(s.t.Context(), http.MethodPost, s.server.URL+"/",
		bytes.NewReader(encoded))
	require.NoError(s.t, err)

	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+testAccount+"/20250101/"+testRegion+
		"/sqs/aws4_request, SignedHeaders=host, Signature=0")
	req.Header.Set("Content-Type", "application/x-amz-json-1.0")
	req.Header.Set("X-Amz-Target", "AmazonSQS."+operation)

	r := s.do(req)
	require.Equal(s.t, http.StatusOK, r.status, r.body)

	var out map[string]any
	if r.body != "" {
		require.NoError(s.t, json.Unmarshal([]byte(r.body), &out), r.body)
	}

	return out
}

// topicWithQueue makes a topic and a queue subscribed to it with raw delivery,
// and returns the topic's ARN and the queue's URL.
func (s *stack) topicWithQueue(name string) (topicARN, queueURL string) {
	s.t.Helper()

	topicARN = s.snsOK("CreateTopic", "Name", name).field("TopicArn")
	queueURL, _ = s.sqsCall("CreateQueue", map[string]any{"QueueName": name})["QueueUrl"].(string)
	require.NotEmpty(s.t, queueURL)

	s.snsOK("Subscribe", "TopicArn", topicARN, "Protocol", "sqs",
		"Endpoint", "arn:aws:sqs:"+testRegion+":"+testAccount+":"+name,
		"Attributes.entry.1.key", "RawMessageDelivery", "Attributes.entry.1.value", "true")

	return topicARN, queueURL
}

// receive waits until the queue holds n messages and returns their bodies in
// the order they arrived.
func (s *stack) receive(queueURL string, n int) []string {
	s.t.Helper()

	var bodies []string

	require.Eventually(s.t, func() bool {
		out := s.sqsCall("ReceiveMessage", map[string]any{"QueueUrl": queueURL, "MaxNumberOfMessages": 10})

		msgs, _ := out["Messages"].([]any)
		for _, m := range msgs {
			msg, _ := m.(map[string]any)
			body, _ := msg["Body"].(string)
			handle, _ := msg["ReceiptHandle"].(string)
			bodies = append(bodies, body)
			s.sqsCall("DeleteMessage", map[string]any{"QueueUrl": queueURL, "ReceiptHandle": handle})
		}

		return len(bodies) >= n
	}, waitFor, pollEvery)

	require.Len(s.t, bodies, n, bodies)

	return bodies
}

// mailbox is a listing of the developer endpoint at path.
type mailbox struct {
	Messages []map[string]any `json:"messages"`
}

// mail lists the mailbox at path, a path with its query.
func (s *stack) mail(path string) (mailbox, string) {
	s.t.Helper()

	req, err := http.NewRequestWithContext(s.t.Context(), http.MethodGet, s.server.URL+path, nil)
	require.NoError(s.t, err)

	r := s.do(req)
	require.Equal(s.t, http.StatusOK, r.status, r.body)

	var box mailbox
	require.NoError(s.t, json.Unmarshal([]byte(r.body), &box), r.body)

	return box, r.body
}

// deleteMail deletes at path, a path with its query, and requires a 204.
func (s *stack) deleteMail(path string) {
	s.t.Helper()

	req, err := http.NewRequestWithContext(s.t.Context(), http.MethodDelete, s.server.URL+path, nil)
	require.NoError(s.t, err)

	r := s.do(req)
	require.Equal(s.t, http.StatusNoContent, r.status, r.body)
}

// sendEmail verifies sender and sends one text email to recipient with the
// extra params, and returns its message id.
func (s *stack) sendEmail(params ...string) string {
	s.t.Helper()

	s.sesOK("VerifyEmailIdentity", "EmailAddress", sender)

	call := make([]string, 0, len(params)+8)
	call = append(call,
		"Source", sender, "Destination.ToAddresses.member.1", recipient,
		"Message.Subject.Data", "hello", "Message.Body.Text.Data", "text body")
	call = append(call, params...)

	id := s.sesOK("SendEmail", call...).field("MessageId")
	require.NotEmpty(s.t, id)

	return id
}
