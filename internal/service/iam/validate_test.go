package iam_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/service/iam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	codeMalformedPolicy = "MalformedPolicyDocument"

	opCreateRole               = "CreateRole"
	opGetRole                  = "GetRole"
	opDeleteRole               = "DeleteRole"
	opTagRole                  = "TagRole"
	opUntagRole                = "UntagRole"
	opListRoleTags             = "ListRoleTags"
	opCreatePolicy             = "CreatePolicy"
	opListPolicies             = "ListPolicies"
	opListPolicyVersions       = "ListPolicyVersions"
	opListPolicyTags           = "ListPolicyTags"
	opPutRolePolicy            = "PutRolePolicy"
	opGetRolePolicy            = "GetRolePolicy"
	opDeleteRolePolicy         = "DeleteRolePolicy"
	opListRolePolicies         = "ListRolePolicies"
	opAttachRolePolicy         = "AttachRolePolicy"
	opDetachRolePolicy         = "DetachRolePolicy"
	opListAttachedRolePolicies = "ListAttachedRolePolicies"
	opCreateUser               = "CreateUser"
	opDeleteUser               = "DeleteUser"
	opCreateAccessKey          = "CreateAccessKey"
	opDeleteAccessKey          = "DeleteAccessKey"
	opListAccessKeys           = "ListAccessKeys"
	opCreatePolicyVersion      = "CreatePolicyVersion"
	memberRoleName             = "roleName"
	memberPath                 = "path"
	memberDescription          = "description"
	memberMaxSession           = "maxSessionDuration"
	memberPathPrefix           = "pathPrefix"
	memberMaxItems             = "maxItems"
	memberPolicyName           = "policyName"
	memberUserName             = "userName"
	memberAccessKeyID          = "accessKeyId"
	badName                    = "a b"

	pathParam     = "Path"
	prefixParam   = "PathPrefix"
	maxItemsParam = "MaxItems"

	namePattern       = `Member must satisfy regular expression pattern: [\w+=,.@-]+`
	pathPattern       = `Member must satisfy regular expression pattern: (\u002F)|(\u002F[\u0021-\u007E]+\u002F)`
	policyPathPattern = `Member must satisfy regular expression pattern: ((/[A-Za-z0-9\.,\+@=_-]+)*)/`
	maxItemsOver      = "Member must have value less than or equal to 1000"
	maxItemsZero      = "Member must have value greater than or equal to 1"
	maxLength64       = "Member must have length less than or equal to 64"
	maxLength128      = "Member must have length less than or equal to 128"
	maxLength1000     = "Member must have length less than or equal to 1000"
)

// oneFailure is the message of a call that breaks one constraint.
func oneFailure(member, rule string) string {
	return "1 validation error detected: Value at '" + member + "' failed to satisfy constraint: " + rule
}

// TestEveryCheckedMemberIsRefused sends, for each member of each served
// operation that has a checked constraint, a value that breaks it, so a
// handler that leaves out its check fails here.
func TestEveryCheckedMemberIsRefused(t *testing.T) {
	long65, long129 := strings.Repeat("a", 65), strings.Repeat("a", 129)
	arn := "arn:aws:iam::000000000000:policy/p"
	longText := strings.Repeat("d", 1001)

	type refusal struct {
		params []string
		member string
		rule   string
	}

	tests := map[string][]refusal{
		opCreateRole: {
			{[]string{roleParam, badName, trustParam, trustPolicy}, memberRoleName, namePattern},
			{[]string{roleParam, long65, trustParam, trustPolicy}, memberRoleName, maxLength64},
			{[]string{roleParam, "r", trustParam, trustPolicy, pathParam, "a"}, memberPath, pathPattern},
			{[]string{roleParam, "r", trustParam, trustPolicy, "Description", longText}, memberDescription, maxLength1000},
			{
				[]string{roleParam, "r", trustParam, trustPolicy, "MaxSessionDuration", "3599"},
				memberMaxSession, "Member must have value greater than or equal to 3600",
			},
			{
				[]string{roleParam, "r", trustParam, trustPolicy, "MaxSessionDuration", "43201"},
				memberMaxSession, "Member must have value less than or equal to 43200",
			},
		},
		opGetRole:    {{[]string{roleParam, badName}, memberRoleName, namePattern}},
		opDeleteRole: {{[]string{roleParam, badName}, memberRoleName, namePattern}},
		opListRoles: {
			{
				[]string{prefixParam, "a"},
				memberPathPrefix,
				`Member must satisfy regular expression pattern: \u002F[\u0021-\u007F]*`,
			},
			{[]string{maxItemsParam, "0"}, memberMaxItems, maxItemsZero},
			{[]string{maxItemsParam, "1001"}, memberMaxItems, maxItemsOver},
		},
		opTagRole: {{
			[]string{roleParam, badName, "Tags.member.1.Key", "k", "Tags.member.1.Value", "v"},
			memberRoleName, namePattern,
		}},
		opUntagRole: {{[]string{roleParam, badName, "TagKeys.member.1", "k"}, memberRoleName, namePattern}},
		opListRoleTags: {
			{[]string{roleParam, badName}, memberRoleName, namePattern},
			{[]string{roleParam, "r", maxItemsParam, "0"}, memberMaxItems, maxItemsZero},
		},
		opCreatePolicy: {
			{[]string{policyParam, badName, docParam, permissions}, memberPolicyName, namePattern},
			{[]string{policyParam, long129, docParam, permissions}, memberPolicyName, maxLength128},
			{[]string{policyParam, "p", docParam, permissions, pathParam, "/a"}, memberPath, policyPathPattern},
			{[]string{policyParam, "p", docParam, permissions, "Description", longText}, memberDescription, maxLength1000},
		},
		opListPolicies: {
			{[]string{prefixParam, "a"}, memberPathPrefix, policyPathPattern},
			{[]string{maxItemsParam, "0"}, memberMaxItems, maxItemsZero},
		},
		opListPolicyVersions: {{[]string{arnParam, arn, maxItemsParam, "0"}, memberMaxItems, maxItemsZero}},
		opListPolicyTags:     {{[]string{arnParam, arn, maxItemsParam, "0"}, memberMaxItems, maxItemsZero}},
		opPutRolePolicy: {
			{[]string{roleParam, badName, policyParam, "p", docParam, permissions}, memberRoleName, namePattern},
			{[]string{roleParam, "r", policyParam, badName, docParam, permissions}, memberPolicyName, namePattern},
		},
		opGetRolePolicy: {
			{[]string{roleParam, badName, policyParam, "p"}, memberRoleName, namePattern},
			{[]string{roleParam, "r", policyParam, badName}, memberPolicyName, namePattern},
		},
		opDeleteRolePolicy: {
			{[]string{roleParam, badName, policyParam, "p"}, memberRoleName, namePattern},
			{[]string{roleParam, "r", policyParam, badName}, memberPolicyName, namePattern},
		},
		opListRolePolicies: {
			{[]string{roleParam, badName}, memberRoleName, namePattern},
			{[]string{roleParam, "r", maxItemsParam, "0"}, memberMaxItems, maxItemsZero},
		},
		opAttachRolePolicy: {{[]string{roleParam, badName, arnParam, arn}, memberRoleName, namePattern}},
		opDetachRolePolicy: {{[]string{roleParam, badName, arnParam, arn}, memberRoleName, namePattern}},
		opListAttachedRolePolicies: {
			{[]string{roleParam, badName}, memberRoleName, namePattern},
			{[]string{roleParam, "r", prefixParam, "a"}, memberPathPrefix, policyPathPattern},
			{[]string{roleParam, "r", maxItemsParam, "0"}, memberMaxItems, maxItemsZero},
		},
		opCreateUser: {
			{[]string{userParam, badName}, memberUserName, namePattern},
			{[]string{userParam, long65}, memberUserName, maxLength64},
			{[]string{userParam, "u", pathParam, "/a"}, memberPath, pathPattern},
		},
		opDeleteUser:      {{[]string{userParam, long129}, memberUserName, maxLength128}},
		opCreateAccessKey: {{[]string{userParam, badName}, memberUserName, namePattern}},
		opDeleteAccessKey: {
			{
				[]string{keyIDParam, "LKIA-0000000000000000"},
				memberAccessKeyID,
				`Member must satisfy regular expression pattern: [\w]+`,
			},
			{[]string{keyIDParam, "LKIA0000"}, memberAccessKeyID, "Member must have length greater than or equal to 16"},
			{[]string{keyIDParam, "LKIA0000000000000000", userParam, badName}, memberUserName, namePattern},
		},
		opListAccessKeys: {
			{[]string{userParam, badName}, memberUserName, namePattern},
			{[]string{maxItemsParam, "1001"}, memberMaxItems, maxItemsOver},
		},
	}

	c := newClient(t)

	for op, refusals := range tests {
		for _, tt := range refusals {
			t.Run(op+"/"+tt.member, func(t *testing.T) {
				got := c.fails(http.StatusBadRequest, codeValidation, op, tt.params...)
				assert.Equal(t, oneFailure(tt.member, tt.rule), got)
			})
		}
	}
}

// TestEmptyNameBreaksTwoConstraints checks every failure is reported, in the
// model's order: the pattern, then the length.
func TestEmptyNameBreaksTwoConstraints(t *testing.T) {
	c := newClient(t)

	assert.Equal(t, "2 validation errors detected: "+
		"Value at 'roleName' failed to satisfy constraint: "+namePattern+"; "+
		"Value at 'roleName' failed to satisfy constraint: Member must have length greater than or equal to 1",
		c.fails(http.StatusBadRequest, codeValidation, opCreateRole, roleParam, "", trustParam, trustPolicy))
	c.fails(http.StatusBadRequest, codeValidation, opCreateUser, userParam, "")

	roles := decode[listRolesResult](t, c.ok(opListRoles)).Roles
	assert.Empty(t, roles, "a refused call stores nothing")
}

// TestEdgeNamesSurviveASnapshot builds state through the API with the longest
// names and every character the patterns allow, snapshots it, restores it into
// a new provider, and checks the restored state snapshots to the same bytes.
func TestEdgeNamesSurviveASnapshot(t *testing.T) {
	p := iam.New(nil)
	c := clientWith(t, p, nil).as(userAccount)

	roleName := "Az09_+=,.@-" + strings.Repeat("r", 53)
	userName := "Az09_+=,.@-" + strings.Repeat("u", 53)
	policyName := "Az09_+=,.@-" + strings.Repeat("p", 117)

	c.ok(opCreateRole, roleParam, roleName, trustParam, trustPolicy, pathParam, "/a/b~!/",
		"MaxSessionDuration", "43200", "Description", strings.Repeat("d", 1000))
	c.ok(opPutRolePolicy, roleParam, roleName, policyParam, policyName, docParam, permissions)

	pol := decode[createPolicyResult](t, c.ok(opCreatePolicy, policyParam, policyName, docParam, permissions,
		pathParam, "/p.q/r@s/")).Policy
	c.ok(opAttachRolePolicy, roleParam, roleName, arnParam, pol.Arn)

	c.ok(opCreateUser, userParam, userName, pathParam, "/x/")
	c.ok(opCreateAccessKey, userParam, userName)
	c.ok(opCreateAccessKey, userParam, userName)

	var first bytes.Buffer
	require.NoError(t, p.Snapshot(&first))

	restored := iam.New(nil)
	require.NoError(t, restored.Restore(bytes.NewReader(first.Bytes())))

	var second bytes.Buffer
	require.NoError(t, restored.Snapshot(&second))
	assert.Equal(t, first.String(), second.String())

	r := clientWith(t, restored, nil).as(userAccount)
	assert.Equal(t, "/a/b~!/", decode[getRoleResult](t, r.ok(opGetRole, roleParam, roleName)).Role.Path)
	assert.Len(t, decode[listAccessKeysResult](t, r.ok(opListAccessKeys, userParam, userName)).Keys, 2)
}

type listAccessKeysResult struct {
	Keys        []xmlAccessKey `xml:"ListAccessKeysResult>AccessKeyMetadata>member"`
	IsTruncated bool           `xml:"ListAccessKeysResult>IsTruncated"`
	Marker      string         `xml:"ListAccessKeysResult>Marker"`
}

// TestAccessKeysOfTheSigningUser checks CreateAccessKey and ListAccessKeys
// without a UserName act on the user whose key signed the call, as moto's do,
// and DeleteAccessKey without one finds the key's own user.
func TestAccessKeysOfTheSigningUser(t *testing.T) {
	c := newClient(t).as(userAccount)

	c.ok(opCreateUser, userParam, "dev")
	first := decode[createAccessKeyResult](t, c.ok(opCreateAccessKey, userParam, "dev")).Key

	signed := c.as(first.AccessKeyID)
	second := decode[createAccessKeyResult](t, signed.ok(opCreateAccessKey)).Key
	assert.Equal(t, "dev", second.UserName)

	listed := decode[listAccessKeysResult](t, signed.ok(opListAccessKeys))
	require.Len(t, listed.Keys, 2)
	assert.Equal(t, []string{first.AccessKeyID, second.AccessKeyID},
		[]string{listed.Keys[0].AccessKeyID, listed.Keys[1].AccessKeyID})
	assert.Equal(t, "dev", listed.Keys[0].UserName)
	assert.Equal(t, "Active", listed.Keys[0].Status)
	assert.Empty(t, listed.Keys[0].SecretAccessKey, "a listing never returns a secret")
	assert.False(t, listed.IsTruncated)

	page := decode[listAccessKeysResult](t, c.ok(opListAccessKeys, userParam, "dev", maxItemsParam, "1"))
	assert.True(t, page.IsTruncated)
	assert.Equal(t, "1", page.Marker)

	c.ok(opDeleteAccessKey, keyIDParam, second.AccessKeyID)
	assert.Len(t, decode[listAccessKeysResult](t, c.ok(opListAccessKeys, userParam, "dev")).Keys, 1)

	// The default key is no user's.
	assert.Equal(t, "The Access Key with id test cannot be found",
		newClient(t).fails(http.StatusNotFound, codeNoSuchEntity, opListAccessKeys))
	assert.Equal(t, "The Access Key with id test cannot be found",
		newClient(t).fails(http.StatusNotFound, codeNoSuchEntity, opCreateAccessKey))
	c.fails(http.StatusNotFound, codeNoSuchEntity, opListAccessKeys, userParam, "ghost")
}

// policyCase is one document of testdata/policy-documents.json and the
// message moto's IAMPolicyDocumentValidator refused it with, "" when it took
// it. The file is the output of that validator, run in the LocalStack image
// the parity ledger pins, over documents written to reach each of its checks.
type policyCase struct {
	Document string `json:"document"`
	Message  string `json:"message"`
}

// TestPolicyDocumentsAsMoto checks CreatePolicy, PutRolePolicy and
// CreatePolicyVersion refuse each recorded document with moto's message, and
// take each one moto takes.
func TestPolicyDocumentsAsMoto(t *testing.T) {
	raw, err := os.ReadFile("testdata/policy-documents.json")
	require.NoError(t, err)

	var cases []policyCase
	require.NoError(t, json.Unmarshal(raw, &cases))
	require.NotEmpty(t, cases)

	c := newClient(t)
	c.createRole("r")
	pol := c.createPolicy("versions")

	for i, tt := range cases {
		name := fmt.Sprintf("p%d", i)

		if tt.Message == "" {
			c.ok(opCreatePolicy, policyParam, name, docParam, tt.Document)
			c.ok(opPutRolePolicy, roleParam, "r", policyParam, name, docParam, tt.Document)

			continue
		}

		for _, call := range [][]string{
			{opCreatePolicy, policyParam, name, docParam, tt.Document},
			{opPutRolePolicy, roleParam, "r", policyParam, name, docParam, tt.Document},
			{opCreatePolicyVersion, arnParam, pol.Arn, docParam, tt.Document},
		} {
			got := c.fails(http.StatusBadRequest, codeMalformedPolicy, call[0], call[1:]...)
			assert.Equal(t, tt.Message, got, "%s %q", call[0], tt.Document)
		}
	}
}
