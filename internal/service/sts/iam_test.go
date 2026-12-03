package sts_test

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
	"github.com/kylecannon/gostack/internal/service/sts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// userAccount is the account test_get_caller_identity_user_access_key makes
// its user in, by signing with the account ID as the access key.
const (
	userAccount   = "123123123123"
	paramUserName = "UserName"
	userName      = "dev"
	iamAPIVersion = "2010-05-08"
	paramVersion  = "Version"
)

// withIAM is one gateway that serves STS and IAM, wired as cmd/gostack wires
// them: STS reads a role's RoleId from IAM through the gateway and asks IAM
// for the owner of a user's access key.
type withIAM struct {
	server *httptest.Server
	sts    *sts.Provider
}

func newWithIAM(t *testing.T, parity bool) *withIAM {
	t.Helper()

	stsProvider := sts.New(func() bool { return parity })
	iamProvider := iam.New(func() bool { return parity })
	stsProvider.UseUsers(iamProvider.UserOfAccessKey)

	regs := []service.Registration{stsProvider.Registration(), iamProvider.Registration()}
	settings := func() gateway.Settings {
		return gateway.Settings{Listen: []string{listenAddress}, ParityAWSAccessKeyID: parity}
	}

	g, err := gateway.New(settings, regs, nil, nil)
	require.NoError(t, err)

	for i := range regs {
		if regs[i].Bind != nil {
			regs[i].Bind(g.InternalHandler())
		}
	}

	server := httptest.NewServer(g.Handler())
	t.Cleanup(server.Close)

	return &withIAM{server: server, sts: stsProvider}
}

// iam sends an IAM query call signed with accessKey and decodes its answer
// into out.
func (w *withIAM) iam(t *testing.T, accessKey string, out any, params url.Values) {
	t.Helper()

	params.Set(paramVersion, iamAPIVersion)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, w.server.URL+"/",
		strings.NewReader(params.Encode()))
	require.NoError(t, err)

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+accessKey+"/20130524/"+region+
		"/iam/aws4_request, SignedHeaders=host;x-amz-date, Signature=abc")

	resp, err := w.server.Client().Do(req)
	require.NoError(t, err)

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(body))
	require.NoError(t, xml.Unmarshal(body, out), string(body))
}

type iamRole struct {
	RoleID string `xml:"CreateRoleResult>Role>RoleId"`
	Arn    string `xml:"CreateRoleResult>Role>Arn"`
}

func (w *withIAM) createRole(t *testing.T, name, path string) iamRole {
	t.Helper()

	var role iamRole
	w.iam(t, defaultKey, &role, url.Values{
		paramAction: {"CreateRole"}, "RoleName": {name}, "Path": {path},
		"AssumeRolePolicyDocument": {`{"Version":"2012-10-17","Statement":[]}`},
	})

	return role
}

// Test_AssumeRole_namesTheSessionAfterTheIAMRole is test_assume_role's
// <role-id:1>: the AssumedRoleId of a role IAM holds starts with its RoleId,
// as moto's AssumedRole.user_id reads it from IAM. A role IAM does not hold,
// or one whose ARN differs in its path, gets a new ID.
func Test_AssumeRole_namesTheSessionAfterTheIAMRole(t *testing.T) {
	w := newWithIAM(t, false)
	role := w.createRole(t, "exec", "/service/")

	got := assumeRole(t, w.server, defaultKey, role.Arn, session1).AssumedRoleUser
	assert.Equal(t, role.RoleID+":"+session1, got.AssumedRoleID)
	assert.Equal(t, role.RoleID+":"+session1, callerIdentity(t, w.server,
		assumeRole(t, w.server, defaultKey, role.Arn, session1).Credentials.AccessKeyID).UserID,
		"the session keeps the ID")

	// An ARN that XML escapes is read as itself.
	escaped := w.createRole(t, "amp", "/a&b<c/")
	assert.Equal(t, escaped.RoleID+":"+session1,
		assumeRole(t, w.server, defaultKey, escaped.Arn, session1).AssumedRoleUser.AssumedRoleID)

	for name, arn := range map[string]string{
		"no such role":    "arn:aws:iam::000000000000:role/ghost",
		"another path":    "arn:aws:iam::000000000000:role/exec",
		"another account": "arn:aws:iam::111111111111:role/service/exec",
	} {
		t.Run(name, func(t *testing.T) {
			id := assumeRole(t, w.server, defaultKey, arn, session1).AssumedRoleUser.AssumedRoleID
			assert.True(t, strings.HasPrefix(id, "AROA"), id)
			assert.NotEqual(t, role.RoleID+":"+session1, id)
		})
	}
}

type iamUser struct {
	UserID string `xml:"CreateUserResult>User>UserId"`
	Arn    string `xml:"CreateUserResult>User>Arn"`
}

type iamAccessKey struct {
	ID     string `xml:"CreateAccessKeyResult>AccessKey>AccessKeyId"`
	Secret string `xml:"CreateAccessKeyResult>AccessKey>SecretAccessKey"`
}

// Test_GetCallerIdentity_answersForAUserKey is
// test_get_caller_identity_user_access_key, under both settings of
// PARITY_AWS_ACCESS_KEY_ID: a key of a user made in another account answers
// with that account and that user.
func Test_GetCallerIdentity_answersForAUserKey(t *testing.T) {
	for _, parity := range []bool{true, false} {
		t.Run(map[bool]string{true: "parity", false: "local"}[parity], func(t *testing.T) {
			w := newWithIAM(t, parity)

			var user iamUser
			w.iam(t, userAccount, &user, url.Values{paramAction: {"CreateUser"}, paramUserName: {userName}})

			var key iamAccessKey
			w.iam(t, userAccount, &key, url.Values{paramAction: {"CreateAccessKey"}, paramUserName: {userName}})

			got := callerIdentity(t, w.server, key.ID)
			assert.Equal(t, userAccount, got.Account)
			assert.Equal(t, user.Arn, got.Arn)
			assert.Equal(t, user.UserID, got.UserID)

			var deleted struct{}
			w.iam(t, userAccount, &deleted, url.Values{
				paramAction: {"DeleteAccessKey"}, paramUserName: {userName}, "AccessKeyId": {key.ID},
			})

			got = callerIdentity(t, w.server, key.ID)
			assert.Equal(t, rootUserID, got.UserID, "a deleted key is no user's")
			assert.Equal(t, "arn:aws:iam::"+userAccount+":root", got.Arn)
		})
	}
}

// Test_SecretOf checks the secret S3 checks a presigned URL with: an assumed
// role's credentials have theirs, a federated user's and an unknown key's
// have none.
func Test_SecretOf(t *testing.T) {
	w := newWithIAM(t, false)

	creds := assumeRole(t, w.server, defaultKey, "arn:aws:iam::000000000000:role/r", session1).Credentials

	secret, found := w.sts.SecretOf(creds.AccessKeyID)
	require.True(t, found)
	assert.Equal(t, creds.SecretAccessKey, secret)

	federated := decode[struct {
		Credentials credentials `xml:"GetFederationTokenResult>Credentials"`
	}](t, call(t, w.server, defaultKey, url.Values{paramAction: {"GetFederationToken"}, "Name": {"federated"}}, ""))

	_, found = w.sts.SecretOf(federated.Credentials.AccessKeyID)
	assert.False(t, found, "moto keeps a federated user's key out of IAM")

	_, found = w.sts.SecretOf(defaultKey)
	assert.False(t, found)

	_, found = w.sts.SecretOf(lsiaAccount)
	assert.False(t, found, "a key STS never issued")
}
