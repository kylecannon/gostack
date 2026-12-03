package iam_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/account"
	"github.com/kylecannon/gostack/internal/service/iam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	userParam  = "UserName"
	keyIDParam = "AccessKeyId"
	// userAccount is the account test_get_caller_identity_user_access_key
	// creates its user in, by signing with the account ID as the access key.
	userAccount = "123123123123"
)

type xmlUser struct {
	Path     string `xml:"Path"`
	UserName string `xml:"UserName"`
	UserID   string `xml:"UserId"`
	Arn      string `xml:"Arn"`
}

type createUserResult struct {
	User xmlUser `xml:"CreateUserResult>User"`
}

type xmlAccessKey struct {
	UserName        string `xml:"UserName"`
	AccessKeyID     string `xml:"AccessKeyId"`
	Status          string `xml:"Status"`
	SecretAccessKey string `xml:"SecretAccessKey"`
	CreateDate      string `xml:"CreateDate"`
}

type createAccessKeyResult struct {
	Key xmlAccessKey `xml:"CreateAccessKeyResult>AccessKey"`
}

// TestUserAccessKeyRoundTrip is what test_get_caller_identity_user_access_key
// does in IAM: a user and an access key in another account, the key found by
// the lookups STS and S3 are wired to, then both deleted, after which the key
// is found by neither.
func TestUserAccessKeyRoundTrip(t *testing.T) {
	p := iam.New(nil)
	c := clientWith(t, p, nil).as(userAccount)

	created := decode[createUserResult](t, c.ok("CreateUser", userParam, "dev")).User
	assert.Equal(t, "arn:aws:iam::"+userAccount+":user/dev", created.Arn)
	assert.Equal(t, "/", created.Path)
	assert.True(t, strings.HasPrefix(created.UserID, "AIDA"), created.UserID)
	assert.Len(t, created.UserID, 21)

	key := decode[createAccessKeyResult](t, c.ok("CreateAccessKey", userParam, "dev")).Key
	assert.Equal(t, "dev", key.UserName)
	assert.Equal(t, "Active", key.Status)
	assert.Len(t, key.SecretAccessKey, 40)
	assert.NotEmpty(t, key.CreateDate)
	assert.True(t, strings.HasPrefix(key.AccessKeyID, account.PrefixLocalUser), key.AccessKeyID)
	assert.Equal(t, userAccount, account.FromAccessKey(key.AccessKeyID, false),
		"the key carries the account it was created in")

	secret, found := p.SecretOf(key.AccessKeyID)
	require.True(t, found)
	assert.Equal(t, key.SecretAccessKey, secret)

	userID, arn, found := p.UserOfAccessKey(userAccount, key.AccessKeyID)
	require.True(t, found)
	assert.Equal(t, created.UserID, userID)
	assert.Equal(t, created.Arn, arn)

	_, _, found = p.UserOfAccessKey(defaultAccount, key.AccessKeyID)
	assert.False(t, found, "a key is its own account's")

	assert.Equal(t, "Cannot delete entity, must delete access keys first.",
		c.fails(http.StatusConflict, codeDeleteConflict, "DeleteUser", userParam, "dev"))

	c.ok("DeleteAccessKey", keyIDParam, key.AccessKeyID, userParam, "dev")

	_, found = p.SecretOf(key.AccessKeyID)
	assert.False(t, found, "a deleted key has no secret")

	_, _, found = p.UserOfAccessKey(userAccount, key.AccessKeyID)
	assert.False(t, found, "a deleted key has no user")

	c.ok("DeleteUser", userParam, "dev")
	c.fails(http.StatusNotFound, codeNoSuchEntity, "DeleteUser", userParam, "dev")
}

// TestAccessKeyPrefixFollowsParity checks a key has the prefix of a real one
// under PARITY_AWS_ACCESS_KEY_ID, and still decodes to its account.
func TestAccessKeyPrefixFollowsParity(t *testing.T) {
	p := iam.New(func() bool { return true })
	c := clientWith(t, p, nil).as(userAccount)

	c.ok("CreateUser", userParam, "dev")
	key := decode[createAccessKeyResult](t, c.ok("CreateAccessKey", userParam, "dev")).Key

	assert.True(t, strings.HasPrefix(key.AccessKeyID, account.PrefixUser), key.AccessKeyID)
	assert.Equal(t, userAccount, account.FromAccessKey(key.AccessKeyID, true))

	secret, found := p.SecretOf(key.AccessKeyID)
	require.True(t, found)
	assert.Equal(t, key.SecretAccessKey, secret)
}

// TestUserRefusals checks the errors of the user and key operations.
func TestUserRefusals(t *testing.T) {
	c := newClient(t)

	c.ok("CreateUser", userParam, "u")
	assert.Equal(t, "User u already exists",
		c.fails(http.StatusConflict, "EntityAlreadyExists", "CreateUser", userParam, "u"))

	assert.Equal(t, "The user with name ghost cannot be found.",
		c.fails(http.StatusNotFound, codeNoSuchEntity, "CreateAccessKey", userParam, "ghost"))

	first := decode[createAccessKeyResult](t, c.ok("CreateAccessKey", userParam, "u")).Key
	c.ok("CreateAccessKey", userParam, "u")
	assert.Equal(t, "Cannot exceed quota for AccessKeysPerUser: 2",
		c.fails(http.StatusConflict, "LimitExceeded", "CreateAccessKey", userParam, "u"))

	c.ok("CreateUser", userParam, "other")
	assert.Equal(t, "The Access Key with id "+first.AccessKeyID+" cannot be found",
		c.fails(http.StatusNotFound, codeNoSuchEntity, "DeleteAccessKey", keyIDParam, first.AccessKeyID,
			userParam, "other"), "a key is deleted only through its own user")
	c.fails(http.StatusNotFound, codeNoSuchEntity, "DeleteAccessKey", keyIDParam, first.AccessKeyID,
		userParam, "ghost")
	c.fails(http.StatusNotFound, codeNoSuchEntity, "DeleteAccessKey", keyIDParam, "LKIANOSUCHKEY0000000")

	c.ok("DeleteAccessKey", keyIDParam, first.AccessKeyID)
	c.fails(http.StatusNotFound, codeNoSuchEntity, "DeleteAccessKey", keyIDParam, first.AccessKeyID)
}

// TestResetForgetsAccessKeys checks a key stops resolving once its account is
// reset.
func TestResetForgetsAccessKeys(t *testing.T) {
	p := iam.New(nil)
	c := clientWith(t, p, nil).as(userAccount)

	c.ok("CreateUser", userParam, "u")
	key := decode[createAccessKeyResult](t, c.ok("CreateAccessKey", userParam, "u")).Key

	p.Reset("", "")

	_, found := p.SecretOf(key.AccessKeyID)
	assert.False(t, found)
}
