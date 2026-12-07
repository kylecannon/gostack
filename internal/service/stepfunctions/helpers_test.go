package stepfunctions_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// sfnName is the name the engine keys the state of Step Functions by.
const sfnName = "stepfunctions"

// Strings the tests repeat.
const (
	amzJSON10               = "application/x-amz-json-1.0"
	runName                 = "run"
	kName                   = "name"
	kDefinition             = "definition"
	kRoleArn                = "roleArn"
	kType                   = "type"
	kStateMachineArn        = "stateMachineArn"
	kStateMachineVersionArn = "stateMachineVersionArn"
	kStateMachineAliasArn   = "stateMachineAliasArn"
	kRoutingConfiguration   = "routingConfiguration"
	kWeight                 = "weight"
	kPublish                = "publish"
	kDescription            = "description"
	kRevisionID             = "revisionId"
	kMaxResults             = "maxResults"
	kNextToken              = "nextToken"
	kResourceArn            = "resourceArn"
	kTags                   = "tags"
	kTagKeys                = "tagKeys"
	kKey                    = "key"
	kValue                  = "value"
	kMessage                = "message"
	kLoggingConfiguration   = "loggingConfiguration"
	kLogGroupName           = "logGroupName"
	kVersionDescription     = "versionDescription"
	kIncludeExecutionData   = "includeExecutionData"
	kDestinations           = "destinations"
	kLevel                  = "level"
	kCode                   = "code"
	kSeverity               = "severity"
	logGroup                = "sfn"
	aliasLive               = "live"
	nameShared              = "shared"
	levelError              = "ERROR"
	levelAll                = "ALL"
	express                 = "EXPRESS"

	opCreate        = "CreateStateMachine"
	opDescribe      = "DescribeStateMachine"
	opUpdate        = "UpdateStateMachine"
	opDelete        = "DeleteStateMachine"
	opList          = "ListStateMachines"
	opPublish       = "PublishStateMachineVersion"
	opListVersions  = "ListStateMachineVersions"
	opDeleteVersion = "DeleteStateMachineVersion"
	opCreateAlias   = "CreateStateMachineAlias"
	opDescribeAlias = "DescribeStateMachineAlias"
	opUpdateAlias   = "UpdateStateMachineAlias"
	opDeleteAlias   = "DeleteStateMachineAlias"
	opListAliases   = "ListStateMachineAliases"
	opTag           = "TagResource"
	opUntag         = "UntagResource"
	opListTags      = "ListTagsForResource"
	opValidate      = "ValidateStateMachineDefinition"

	role       = "arn:aws:iam::000000000000:role/sfn"
	arnPrefix  = "arn:aws:states:us-east-1:000000000000:stateMachine:"
	passResult = `{"StartAt":"S","States":{"S":{"Type":"Pass","Result":{"x":1},"End":true}}}`
)

// obj is a json object of a request.
type obj = map[string]any

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.DiscardHandler))

	m.Run()
}

// client calls one gateway that serves Step Functions and CloudWatch Logs.
type client struct {
	t   *testing.T
	url string
}

// newClient serves p, with a CloudWatch Logs of its own bound for the logging
// check.
func newClient(t *testing.T, p *stepfunctions.Provider) *client {
	t.Helper()

	return clientWith(t, p, nil)
}

// clientWith is newClient with eng told about every change.
func clientWith(t *testing.T, p *stepfunctions.Provider, eng gateway.Dirtier) *client {
	t.Helper()

	server := httptest.NewServer(handlerFor(t, p, eng))
	t.Cleanup(server.Close)

	return &client{t: t, url: server.URL}
}

// handlerFor is a gateway handler serving p and a CloudWatch Logs of its own,
// bound for the logging check, and the other services given, with eng told
// about every change.
func handlerFor(tb testing.TB, p *stepfunctions.Provider, eng gateway.Dirtier,
	others ...service.Registration,
) http.Handler {
	tb.Helper()

	settings := func() gateway.Settings { return gateway.Settings{Listen: []string{"0.0.0.0:4566"}} }

	reg := p.Registration()
	regs := append([]service.Registration{reg, logs.New().Registration()}, others...)
	g, err := gateway.New(settings, regs, nil, eng)
	require.NoError(tb, err)

	reg.Bind(g.Handler())

	return g.Handler()
}

// startEngine loads Step Functions from dir through an engine that writes
// format, and returns the engine and a client of the loaded provider.
func startEngine(t *testing.T, dir string, format persist.Format) (*persist.Engine, *client) {
	t.Helper()

	eng := persist.New(persist.Config{
		PersistVarSet: true, BaseDir: dir, Frequency: time.Hour, Formats: []persist.Format{format},
		MountDetector: func(string) bool { return false },
	})

	p := stepfunctions.New(nil)
	eng.Register(sfnName, p.Registration().Persist)
	require.NoError(t, eng.Load(t.Context()))

	return eng, clientWith(t, p, eng)
}

// call sends one call to the service target and returns the status and the
// decoded body.
func (c *client) call(target, op string, body any) (int, map[string]any) {
	c.t.Helper()

	payload, err := json.Marshal(body)
	require.NoError(c.t, err)

	req, err := http.NewRequestWithContext(c.t.Context(), http.MethodPost, c.url+"/", bytes.NewReader(payload))
	require.NoError(c.t, err)

	signing, contentType := "states", amzJSON10
	if target == "Logs_20140328" {
		signing, contentType = "logs", "application/x-amz-json-1.1"
	}

	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-Amz-Target", target+"."+op)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/"+signing+
		"/aws4_request, SignedHeaders=host, Signature=x")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)

	defer func() { require.NoError(c.t, resp.Body.Close()) }()

	raw, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)

	out := map[string]any{}
	if len(raw) > 0 {
		require.NoError(c.t, json.Unmarshal(raw, &out), string(raw))
	}

	return resp.StatusCode, out
}

// ok sends a Step Functions call that must succeed.
func (c *client) ok(op string, body any) map[string]any {
	c.t.Helper()

	status, out := c.call("AWSStepFunctions", op, body)
	require.Equal(c.t, http.StatusOK, status, "%s: %v", op, out)

	return out
}

// logs sends a CloudWatch Logs call that must succeed.
func (c *client) logs(op string, body any) map[string]any {
	c.t.Helper()

	status, out := c.call("Logs_20140328", op, body)
	require.Equal(c.t, http.StatusOK, status, "%s: %v", op, out)

	return out
}

// fail sends a call that must fail with 400, code and message. An empty
// message is not checked.
func (c *client) fail(op string, body any, code, message string) {
	c.t.Helper()

	got, out := c.call("AWSStepFunctions", op, body)
	require.Equal(c.t, http.StatusBadRequest, got, "%s: %v", op, out)
	require.Equal(c.t, code, out["__type"], "%s: %v", op, out)

	if message != "" {
		require.Equal(c.t, message, out[kMessage], "%s: %v", op, out)
	}
}

// create creates a state machine of passResult and returns its answer.
func (c *client) create(name string, extra obj) map[string]any {
	c.t.Helper()

	body := obj{kName: name, kDefinition: passResult, kRoleArn: role}
	maps.Copy(body, extra)

	return c.ok(opCreate, body)
}

// createARN creates a state machine of passResult and returns its ARN.
func (c *client) createARN(name string, extra obj) string {
	c.t.Helper()

	return str(c.t, c.create(name, extra)[kStateMachineArn])
}

// str is v, which must be a string.
func str(t *testing.T, v any) string {
	t.Helper()

	s, ok := v.(string)
	require.True(t, ok, "%v is not a string", v)

	return s
}

// list returns the objects of a list member.
func list(t *testing.T, out map[string]any, member string) []map[string]any {
	t.Helper()

	raw, ok := out[member].([]any)
	require.True(t, ok, "%s is not a list: %v", member, out)

	items := make([]map[string]any, len(raw))
	for i, item := range raw {
		items[i], ok = item.(map[string]any)
		require.True(t, ok)
	}

	return items
}

// field returns one member of each object.
func field(items []map[string]any, member string) []any {
	values := make([]any, len(items))
	for i, item := range items {
		values[i] = item[member]
	}

	return values
}
