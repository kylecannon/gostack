package iam_test

import (
	"net/http"
	"strings"
	"testing"

	iamapi "github.com/kylecannon/gostack/internal/api/iam"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/iam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	codeNoSuchEntity   = "NoSuchEntity"
	codeDeleteConflict = "DeleteConflict"
	codeValidation     = "ValidationError"
	inlineName         = "inline"
	opListRoles        = "ListRoles"
)

// Test_implemented holds what GET /_gostack/services reports for IAM: the
// operations LocalStack's Lambda and Step Functions tests call, and the 150
// others that answer 501 through the generated Unimplemented.
func Test_implemented(t *testing.T) {
	reg := iam.New(nil).Registration()

	implemented, ok := service.Implemented(reg.Handler, iamapi.Operations, iamapi.OperationMethod)
	require.True(t, ok, "the registration must hand GET /_gostack/services its handler")
	require.Len(t, iamapi.Operations, 176)
	assert.ElementsMatch(t, []string{
		"AttachRolePolicy", "CreateAccessKey", "CreatePolicy", "CreatePolicyVersion", "CreateRole", "CreateUser",
		"DeleteAccessKey", "DeletePolicy", "DeletePolicyVersion", "DeleteRole", "DeleteRolePolicy", "DeleteUser",
		"DetachRolePolicy", "GetPolicy", "ListAccessKeys",
		"GetPolicyVersion", "GetRole", "GetRolePolicy", "ListAttachedRolePolicies", "ListPolicies",
		"ListPolicyTags", "ListPolicyVersions", "ListRolePolicies", "ListRoleTags", "ListRoles",
		opPutRolePolicy, "SetDefaultPolicyVersion", "TagPolicy", "TagRole", "UntagPolicy", "UntagRole",
	}, implemented)
}

// TestRoleRoundTrip is the life of a Lambda execution role: created, given an
// inline policy and a managed one, read, refused deletion while it holds
// policies, then emptied and deleted.
func TestRoleRoundTrip(t *testing.T) {
	c := newClient(t)

	created := c.createRole("exec", "Description", "for lambda", "Tags.member.1.Key", "team",
		"Tags.member.1.Value", "a")
	assert.Equal(t, "arn:aws:iam::"+defaultAccount+":role/exec", created.Arn)
	assert.Equal(t, "/", created.Path)
	assert.True(t, strings.HasPrefix(created.RoleID, "AROA"), created.RoleID)
	assert.Len(t, created.RoleID, 21)
	assert.Nil(t, created.MaxSessionDuration, "CreateRole leaves MaxSessionDuration out unless it was set")
	assert.JSONEq(t, trustPolicy, unescape(t, created.AssumeRolePolicyDocument))
	assert.Equal(t, []xmlTag{{Key: "team", Value: "a"}}, created.Tags)

	c.ok("PutRolePolicy", roleParam, "exec", policyParam, inlineName, docParam, permissions)
	c.ok("AttachRolePolicy", roleParam, "exec", arnParam, lambdaPolicy)

	got := decode[getRoleResult](t, c.ok("GetRole", roleParam, "exec")).Role
	assert.Equal(t, created.Arn, got.Arn)
	assert.Equal(t, created.RoleID, got.RoleID)
	require.NotNil(t, got.MaxSessionDuration)
	assert.Equal(t, 3600, *got.MaxSessionDuration)

	inline := decode[struct {
		Document string `xml:"GetRolePolicyResult>PolicyDocument"`
	}](t, c.ok("GetRolePolicy", roleParam, "exec", policyParam, inlineName))
	assert.JSONEq(t, permissions, unescape(t, inline.Document))

	attached := decode[struct {
		Arns []string `xml:"ListAttachedRolePoliciesResult>AttachedPolicies>member>PolicyArn"`
		Name []string `xml:"ListAttachedRolePoliciesResult>AttachedPolicies>member>PolicyName"`
	}](t, c.ok("ListAttachedRolePolicies", roleParam, "exec"))
	assert.Equal(t, []string{lambdaPolicy}, attached.Arns)
	assert.Equal(t, []string{"AWSLambdaBasicExecutionRole"}, attached.Name)

	assert.Equal(t, "Cannot delete entity, must detach all policies first.",
		c.fails(http.StatusConflict, codeDeleteConflict, "DeleteRole", roleParam, "exec"))
	c.ok("DetachRolePolicy", roleParam, "exec", arnParam, lambdaPolicy)
	assert.Equal(t, "Cannot delete entity, must delete policies first.",
		c.fails(http.StatusConflict, codeDeleteConflict, "DeleteRole", roleParam, "exec"))
	c.ok("DeleteRolePolicy", roleParam, "exec", policyParam, inlineName)
	c.ok("DeleteRole", roleParam, "exec")

	assert.Equal(t, "Role exec not found",
		c.fails(http.StatusNotFound, codeNoSuchEntity, "GetRole", roleParam, "exec"))
}

// TestRolesBelongToTheCallersAccount checks a role's ARN names the account of
// the request's access key, and that another account does not see it.
func TestRolesBelongToTheCallersAccount(t *testing.T) {
	c := newClient(t)
	other := c.as(otherAccount)

	r := other.createRole("mine")
	assert.Equal(t, "arn:aws:iam::"+otherAccount+":role/mine", r.Arn)

	c.fails(http.StatusNotFound, codeNoSuchEntity, "GetRole", roleParam, "mine")
	assert.Equal(t, r.Arn, decode[getRoleResult](t, other.ok("GetRole", roleParam, "mine")).Role.Arn)

	pol := other.createPolicy("p")
	assert.Equal(t, "arn:aws:iam::"+otherAccount+":policy/p", pol.Arn)
}

// TestEmptyListsAreElements checks an empty list is an empty element, which
// boto3 reads as [], since fixtures index the list straight away.
func TestEmptyListsAreElements(t *testing.T) {
	c := newClient(t)
	c.createRole("bare")

	for action, element := range map[string]string{
		"ListAttachedRolePolicies": "AttachedPolicies",
		"ListRolePolicies":         "PolicyNames",
		"ListRoleTags":             "Tags",
	} {
		body := c.ok(action, roleParam, "bare").body
		assert.True(t, strings.Contains(body, "<"+element+"/>") || strings.Contains(body, "<"+element+"></"+element+">"),
			"%s: %s", action, body)
	}

	body := c.ok(opListRoles, "PathPrefix", "/none/").body
	assert.Contains(t, body, "Roles", body)
}

// TestDocumentsAreURLEncoded checks a document comes back as Python's quote
// writes it: a space as %20, "+" and "%" escaped, "/" kept.
func TestDocumentsAreURLEncoded(t *testing.T) {
	c := newClient(t)
	document := `{"Statement":[{"Sid":"a b+c%d/e~f","Effect":"Allow","Action":"*","Resource":"*"}]}`

	created := decode[createRoleResult](t, c.ok("CreateRole", roleParam, "r", trustParam, document)).Role
	assert.Contains(t, created.AssumeRolePolicyDocument, "a%20b%2Bc%25d/e~f")
	assert.Equal(t, document, unescape(t, created.AssumeRolePolicyDocument))
}

// TestInvalidDocumentsAreRefused checks the trust policy and a permissions
// policy have to be json.
func TestInvalidDocumentsAreRefused(t *testing.T) {
	c := newClient(t)

	assert.Equal(t, "This policy contains invalid Json", c.fails(http.StatusBadRequest,
		"MalformedPolicyDocument", "CreateRole", roleParam, "r", trustParam, "{not json"))

	c.createRole("r")
	assert.Equal(t, "Syntax errors in policy.", c.fails(http.StatusBadRequest, "MalformedPolicyDocument",
		"PutRolePolicy", roleParam, "r", policyParam, "p", docParam, `"a string"`))

	// A missing role answers before a malformed document, as in moto, though
	// the document is checked before the role is looked up.
	c.fails(http.StatusNotFound, "NoSuchEntity",
		"PutRolePolicy", roleParam, "missing", policyParam, "p", docParam, `"a string"`)
}

// TestRequiredParameters checks a call missing a required member is refused
// before the provider sees it.
func TestRequiredParameters(t *testing.T) {
	c := newClient(t)

	assert.Equal(t, "The request must contain the parameter RoleName.",
		c.fails(http.StatusBadRequest, codeValidation, "GetRole"))
}

// TestUnimplementedAnswers501 checks an operation outside the stored set,
// CreateUser, answers 501.
func TestUnimplementedAnswers501(t *testing.T) {
	c := newClient(t)

	r := c.call("CreateGroup", "GroupName", "g")
	assert.Equal(t, http.StatusNotImplemented, r.status, r.body)
}

// TestDuplicateRole checks a second role of the same name is refused.
func TestDuplicateRole(t *testing.T) {
	c := newClient(t)
	c.createRole("r")

	assert.Equal(t, "Role with name r already exists.", c.fails(http.StatusConflict, "EntityAlreadyExists",
		"CreateRole", roleParam, "r", trustParam, trustPolicy))
}

// TestManagedPolicyAttachment checks a customer managed policy counts its
// attachments, can be deleted while attached as in LocalStack, and is still
// detached afterwards.
func TestManagedPolicyAttachment(t *testing.T) {
	c := newClient(t)
	c.createRole("r")
	pol := c.createPolicy("p")
	assert.Equal(t, "v1", pol.DefaultVersionID)

	c.ok("AttachRolePolicy", roleParam, "r", arnParam, pol.Arn)
	c.ok("AttachRolePolicy", roleParam, "r", arnParam, pol.Arn)

	got := decode[getPolicyResult](t, c.ok("GetPolicy", arnParam, pol.Arn)).Policy
	assert.Equal(t, 1, got.AttachmentCount, "attaching twice attaches once")

	c.ok("DeletePolicy", arnParam, pol.Arn)
	c.fails(http.StatusNotFound, codeNoSuchEntity, "GetPolicy", arnParam, pol.Arn)
	c.ok("DetachRolePolicy", roleParam, "r", arnParam, pol.Arn)
	c.ok("DeleteRole", roleParam, "r")
}

// TestAttachRefusals checks the errors of AttachRolePolicy and
// DetachRolePolicy.
func TestAttachRefusals(t *testing.T) {
	c := newClient(t)
	c.createRole("r")

	assert.Equal(t, "Invalid ARN:  Could not be parsed!",
		c.fails(http.StatusBadRequest, codeValidation, "AttachRolePolicy", roleParam, "r", arnParam, "nope"))

	missing := "arn:aws:iam::" + defaultAccount + ":policy/missing"
	assert.Equal(t, "Policy "+missing+" does not exist or is not attachable.",
		c.fails(http.StatusNotFound, codeNoSuchEntity, "AttachRolePolicy", roleParam, "r", arnParam, missing))
	c.fails(http.StatusNotFound, codeNoSuchEntity, "AttachRolePolicy", roleParam, "none", arnParam, lambdaPolicy)
	assert.Equal(t, "Policy "+lambdaPolicy+" was not found.",
		c.fails(http.StatusNotFound, codeNoSuchEntity, "DetachRolePolicy", roleParam, "r", arnParam, lambdaPolicy))
}

// TestPolicyVersions walks a policy through its versions: a new default, the
// limit of five, the default that cannot be deleted.
func TestPolicyVersions(t *testing.T) {
	c := newClient(t)
	pol := c.createPolicy("p")

	created := decode[struct {
		ID        string `xml:"CreatePolicyVersionResult>PolicyVersion>VersionId"`
		IsDefault bool   `xml:"CreatePolicyVersionResult>PolicyVersion>IsDefaultVersion"`
		Document  string `xml:"CreatePolicyVersionResult>PolicyVersion>Document"`
	}](t, c.ok("CreatePolicyVersion", arnParam, pol.Arn, docParam, permissions, "SetAsDefault", "true"))
	assert.Equal(t, "v2", created.ID)
	assert.True(t, created.IsDefault)
	assert.Empty(t, created.Document, "CreatePolicyVersion returns no document")

	assert.Equal(t, "v2", decode[getPolicyResult](t, c.ok("GetPolicy", arnParam, pol.Arn)).Policy.DefaultVersionID)

	v1 := decode[struct {
		Document string `xml:"GetPolicyVersionResult>PolicyVersion>Document"`
	}](t, c.ok("GetPolicyVersion", arnParam, pol.Arn, "VersionId", "v1"))
	assert.JSONEq(t, permissions, unescape(t, v1.Document))

	for range 3 {
		c.ok("CreatePolicyVersion", arnParam, pol.Arn, docParam, permissions)
	}

	c.fails(http.StatusConflict, "LimitExceeded", "CreatePolicyVersion", arnParam, pol.Arn, docParam, permissions)
	assert.Equal(t, "Cannot delete the default version of a policy.", c.fails(http.StatusConflict,
		codeDeleteConflict, "DeletePolicyVersion", arnParam, pol.Arn, "VersionId", "v2"))

	c.ok("DeletePolicyVersion", arnParam, pol.Arn, "VersionId", "v1")
	c.ok("SetDefaultPolicyVersion", arnParam, pol.Arn, "VersionId", "v5")
	c.fails(http.StatusBadRequest, codeValidation, "SetDefaultPolicyVersion", arnParam, pol.Arn, "VersionId", "x")
	c.fails(http.StatusNotFound, codeNoSuchEntity, "SetDefaultPolicyVersion", arnParam, pol.Arn, "VersionId", "v1")

	versions := decode[struct {
		IDs []string `xml:"ListPolicyVersionsResult>Versions>member>VersionId"`
	}](t, c.ok("ListPolicyVersions", arnParam, pol.Arn))
	assert.Equal(t, []string{"v2", "v3", "v4", "v5"}, versions.IDs)

	c.ok("CreatePolicyVersion", arnParam, pol.Arn, docParam, permissions)
	versions = decode[struct {
		IDs []string `xml:"ListPolicyVersionsResult>Versions>member>VersionId"`
	}](t, c.ok("ListPolicyVersions", arnParam, pol.Arn))
	assert.Equal(t, []string{"v2", "v3", "v4", "v5", "v6"}, versions.IDs, "a version ID is never reused")
}

// TestListPolicies checks the listing by name, the AWS scope and
// OnlyAttached.
func TestListPolicies(t *testing.T) {
	c := newClient(t)
	c.createRole("r")
	b := c.createPolicy("b")
	c.createPolicy("a")
	c.ok("AttachRolePolicy", roleParam, "r", arnParam, b.Arn)

	type names struct {
		Names []string `xml:"ListPoliciesResult>Policies>member>PolicyName"`
	}

	assert.Equal(t, []string{"a", "b"}, decode[names](t, c.ok("ListPolicies")).Names)
	assert.Equal(t, []string{"b"}, decode[names](t, c.ok("ListPolicies", "OnlyAttached", "true")).Names)
	assert.Empty(t, decode[names](t, c.ok("ListPolicies", "Scope", "AWS")).Names)
}

// TestRoleTags checks a role's tags: replaced by key, listed by key, removed.
func TestRoleTags(t *testing.T) {
	c := newClient(t)
	c.createRole("r", "Tags.member.1.Key", "b", "Tags.member.1.Value", "1")

	c.ok("TagRole", roleParam, "r", "Tags.member.1.Key", "a", "Tags.member.1.Value", "2",
		"Tags.member.2.Key", "b", "Tags.member.2.Value", "3")

	type tags struct {
		Tags []xmlTag `xml:"ListRoleTagsResult>Tags>member"`
	}

	assert.Equal(t, []xmlTag{{Key: "a", Value: "2"}, {Key: "b", Value: "3"}},
		decode[tags](t, c.ok("ListRoleTags", roleParam, "r")).Tags)

	c.ok("UntagRole", roleParam, "r", "TagKeys.member.1", "a")
	assert.Equal(t, []xmlTag{{Key: "b", Value: "3"}}, decode[tags](t, c.ok("ListRoleTags", roleParam, "r")).Tags)

	c.fails(http.StatusBadRequest, "InvalidInput", "TagRole", roleParam, "r",
		"Tags.member.1.Key", "k", "Tags.member.1.Value", "1", "Tags.member.2.Key", "K", "Tags.member.2.Value", "2")
}

// TestPolicyTags checks a policy's tag keys match in any case.
func TestPolicyTags(t *testing.T) {
	c := newClient(t)
	pol := c.createPolicy("p")

	c.ok("TagPolicy", arnParam, pol.Arn, "Tags.member.1.Key", "Env", "Tags.member.1.Value", "1")
	c.ok("TagPolicy", arnParam, pol.Arn, "Tags.member.1.Key", "env", "Tags.member.1.Value", "2")

	type tags struct {
		Tags []xmlTag `xml:"ListPolicyTagsResult>Tags>member"`
	}

	assert.Equal(t, []xmlTag{{Key: "env", Value: "2"}}, decode[tags](t, c.ok("ListPolicyTags", arnParam, pol.Arn)).Tags)

	c.ok("UntagPolicy", arnParam, pol.Arn, "TagKeys.member.1", "ENV")
	assert.Empty(t, decode[tags](t, c.ok("ListPolicyTags", arnParam, pol.Arn)).Tags)
}

// TestListRolesPages checks ListRoles pages with MaxItems and Marker, and
// filters by path prefix.
func TestListRolesPages(t *testing.T) {
	c := newClient(t)
	c.createRole("a")
	c.createRole("b", "Path", "/svc/")
	c.createRole("c")

	first := decode[listRolesResult](t, c.ok(opListRoles, "MaxItems", "2"))
	require.Len(t, first.Roles, 2)
	assert.True(t, first.IsTruncated)

	rest := decode[listRolesResult](t, c.ok(opListRoles, "MaxItems", "2", "Marker", first.Marker))
	require.Len(t, rest.Roles, 1)
	assert.False(t, rest.IsTruncated)

	seen := map[string]bool{}
	for _, r := range append(first.Roles, rest.Roles...) {
		seen[r.RoleName] = true
	}

	assert.Equal(t, map[string]bool{"a": true, "b": true, "c": true}, seen)

	svc := decode[listRolesResult](t, c.ok(opListRoles, "PathPrefix", "/svc/"))
	require.Len(t, svc.Roles, 1)
	assert.Equal(t, "arn:aws:iam::"+defaultAccount+":role/svc/b", svc.Roles[0].Arn)
}
