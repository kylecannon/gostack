package iam_test

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/iam"
	"github.com/stretchr/testify/require"
)

const (
	defaultAccount = "000000000000"
	// otherAccount is an access key that is an account ID, so its calls land
	// in that account.
	otherAccount = "111111111111"

	trustPolicy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow",` +
		`"Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`
	permissions  = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"*"}]}`
	lambdaPolicy = "arn:aws:iam::aws:policy/service-role/AWSLambdaBasicExecutionRole"

	actionParam = "Action"
	roleParam   = "RoleName"
	policyParam = "PolicyName"
	arnParam    = "PolicyArn"
	docParam    = "PolicyDocument"
	trustParam  = "AssumeRolePolicyDocument"
)

// handlerFor runs the real gateway with only IAM registered. eng, when not
// nil, is told about every change.
func handlerFor(tb testing.TB, p *iam.Provider, eng gateway.Dirtier) http.Handler {
	tb.Helper()

	settings := func() gateway.Settings { return gateway.Settings{Listen: []string{"0.0.0.0:4566"}} }

	g, err := gateway.New(settings, []service.Registration{p.Registration()}, nil, eng)
	require.NoError(tb, err)

	return g.Handler()
}

// client sends IAM query calls to a test server.
type client struct {
	t   *testing.T
	url string
	// key is the access key the calls are signed with, which picks the
	// account.
	key string
}

func newClient(t *testing.T) *client {
	t.Helper()

	return clientWith(t, iam.New(nil), nil)
}

func clientWith(t *testing.T, p *iam.Provider, eng gateway.Dirtier) *client {
	t.Helper()

	server := httptest.NewServer(handlerFor(t, p, eng))
	t.Cleanup(server.Close)

	return &client{t: t, url: server.URL, key: "test"}
}

// as is c signed with key.
func (c *client) as(key string) *client {
	return &client{t: c.t, url: c.url, key: key}
}

type reply struct {
	status int
	body   string
}

// call sends action with params, given as name and value pairs.
func (c *client) call(action string, params ...string) reply {
	c.t.Helper()

	values := url.Values{actionParam: {action}, "Version": {"2010-05-08"}}
	for i := 0; i+1 < len(params); i += 2 {
		values.Add(params[i], params[i+1])
	}

	req, err := http.NewRequestWithContext(c.t.Context(), http.MethodPost, c.url+"/",
		strings.NewReader(values.Encode()))
	require.NoError(c.t, err)

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+c.key+
		"/20240101/us-east-1/iam/aws4_request, SignedHeaders=host;x-amz-date, Signature=abc")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(c.t, err)

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)

	return reply{status: resp.StatusCode, body: string(body)}
}

// ok sends action and requires a 200.
func (c *client) ok(action string, params ...string) reply {
	c.t.Helper()

	r := c.call(action, params...)
	require.Equal(c.t, http.StatusOK, r.status, "%s: %s", action, r.body)

	return r
}

// fails sends action and requires an error with code.
func (c *client) fails(status int, code, action string, params ...string) string {
	c.t.Helper()

	r := c.call(action, params...)
	require.Equal(c.t, status, r.status, "%s: %s", action, r.body)

	var e struct {
		Code    string `xml:"Error>Code"`
		Message string `xml:"Error>Message"`
	}

	require.NoError(c.t, xml.Unmarshal([]byte(r.body), &e), r.body)
	require.Equal(c.t, code, e.Code, r.body)

	return e.Message
}

// decode reads the body of r into out.
func decode[T any](t *testing.T, r reply) T {
	t.Helper()

	var out T
	require.NoError(t, xml.Unmarshal([]byte(r.body), &out), r.body)

	return out
}

type xmlTag struct {
	Key   string `xml:"Key"`
	Value string `xml:"Value"`
}

type xmlRole struct {
	RoleName                 string   `xml:"RoleName"`
	RoleID                   string   `xml:"RoleId"`
	Arn                      string   `xml:"Arn"`
	Path                     string   `xml:"Path"`
	AssumeRolePolicyDocument string   `xml:"AssumeRolePolicyDocument"`
	MaxSessionDuration       *int     `xml:"MaxSessionDuration"`
	Tags                     []xmlTag `xml:"Tags>member"`
}

type createRoleResult struct {
	Role xmlRole `xml:"CreateRoleResult>Role"`
}

type getRoleResult struct {
	Role xmlRole `xml:"GetRoleResult>Role"`
}

type listRolesResult struct {
	Roles       []xmlRole `xml:"ListRolesResult>Roles>member"`
	IsTruncated bool      `xml:"ListRolesResult>IsTruncated"`
	Marker      string    `xml:"ListRolesResult>Marker"`
}

type xmlPolicy struct {
	PolicyName       string `xml:"PolicyName"`
	Arn              string `xml:"Arn"`
	DefaultVersionID string `xml:"DefaultVersionId"`
	AttachmentCount  int    `xml:"AttachmentCount"`
}

type createPolicyResult struct {
	Policy xmlPolicy `xml:"CreatePolicyResult>Policy"`
}

type getPolicyResult struct {
	Policy xmlPolicy `xml:"GetPolicyResult>Policy"`
}

// unescape reads a URL-encoded policy document as boto3 does.
func unescape(t *testing.T, document string) string {
	t.Helper()

	out, err := url.PathUnescape(document)
	require.NoError(t, err)

	return out
}

// createRole creates name in c's account with the trust policy and returns
// the role.
func (c *client) createRole(name string, params ...string) xmlRole {
	c.t.Helper()

	r := c.ok("CreateRole", append([]string{roleParam, name, trustParam, trustPolicy}, params...)...)

	return decode[createRoleResult](c.t, r).Role
}

// createPolicy creates a customer managed policy and returns it.
func (c *client) createPolicy(name string) xmlPolicy {
	c.t.Helper()

	r := c.ok("CreatePolicy", policyParam, name, docParam, permissions)

	return decode[createPolicyResult](c.t, r).Policy
}
