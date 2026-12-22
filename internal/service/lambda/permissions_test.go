package lambda_test

import (
	"maps"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// permission is the body of an AddPermission of lambda:InvokeFunction.
func permission(sid, principal string) obj {
	return obj{"StatementId": sid, fieldAction: "lambda:InvokeFunction", "Principal": principal}
}

// with is base with more members.
func with(base, more obj) obj {
	maps.Copy(base, more)

	return base
}

// TestPermissionLifecycle: a statement is added, read back in the policy,
// refused a second time, and removed; the last one removed takes the policy
// with it, and each change renews $LATEST's revision.
func TestPermissionLifecycle(t *testing.T) {
	_, c := newMapper(t, newFakeEngine())

	policyPath := functionsPath + "/" + mappedFunction + "/policy"
	resource := arnPrefix + mappedFunction

	c.fail(http.StatusNotFound, http.MethodGet, policyPath, nil, "ResourceNotFoundException",
		"The resource you requested does not exist.")

	before := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/"+mappedFunction+"/configuration", nil)

	added := c.ok(http.StatusCreated, http.MethodPost, policyPath, with(permission("s3", "s3.amazonaws.com"),
		obj{"SourceArn": "arn:aws:s3:::bucket", "SourceAccount": "000000000000"}))

	want := `{"Sid": "s3", "Effect": "Allow", "Action": "lambda:InvokeFunction", "Resource": "` + resource +
		`", "Principal": {"Service": "s3.amazonaws.com"}, "Condition": {"StringEquals": ` +
		`{"AWS:SourceAccount": "000000000000"}, "ArnLike": {"AWS:SourceArn": "arn:aws:s3:::bucket"}}}`
	assert.Equal(t, want, added["Statement"])

	c.fail(http.StatusConflict, http.MethodPost, policyPath,
		permission("s3", "*"),
		"ResourceConflictException", "The statement id (s3) provided already exists. Please provide a new "+
			"statement id, or remove the existing statement.")
	c.fail(http.StatusBadRequest, http.MethodPost, policyPath,
		permission("x", "nobody"),
		"InvalidParameterValueException",
		"The provided principal was invalid. Please check the principal and try again.")

	policy := c.ok(http.StatusOK, http.MethodGet, policyPath, nil)
	assert.Equal(t, `{"Version": "2012-10-17", "Id": "default", "Statement": [`+want+`]}`, policy["Policy"])
	assert.NotEqual(t, before["RevisionId"], policy["RevisionId"], "adding a statement renews the revision")

	c.fail(http.StatusNotFound, http.MethodDelete, policyPath+"/other", nil, "ResourceNotFoundException",
		"Statement other is not found in resource policy.")
	c.ok(http.StatusNoContent, http.MethodDelete, policyPath+"/s3", nil)
	c.fail(http.StatusNotFound, http.MethodGet, policyPath, nil, "ResourceNotFoundException",
		"The resource you requested does not exist.")

	after := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/"+mappedFunction+"/configuration", nil)
	require.NotEqual(t, policy["RevisionId"], after["RevisionId"], "removing a statement renews the revision")
}
