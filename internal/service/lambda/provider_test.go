package lambda_test

import (
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const arnPrefix = "arn:aws:lambda:us-east-1:000000000000:function:"

// Test_implemented holds the operations Lambda answers. The rest answer 501:
// durable executions, capacity providers and function scaling configs.
func Test_implemented(t *testing.T) {
	reg := lambda.New(func() lambda.Settings { return lambda.Settings{} }, func(string) {}).Registration()

	implemented, ok := service.Implemented(reg.Handler, lambdaapi.Operations, lambdaapi.OperationMethod)
	require.True(t, ok)
	require.ElementsMatch(t, []string{
		"CreateFunction", "GetFunction", "GetFunctionConfiguration", "ListFunctions", "UpdateFunctionCode",
		"UpdateFunctionConfiguration", "DeleteFunction", "PublishVersion", "ListVersionsByFunction",
		"CreateAlias", "GetAlias", "UpdateAlias", "DeleteAlias", "ListAliases", "TagResource", "UntagResource",
		"ListTags", "Invoke", "InvokeWithResponseStream", "InvokeAsync", "CreateEventSourceMapping",
		"GetEventSourceMapping", "UpdateEventSourceMapping",
		"DeleteEventSourceMapping", "ListEventSourceMappings", "PutFunctionEventInvokeConfig",
		"GetFunctionEventInvokeConfig", "UpdateFunctionEventInvokeConfig", "DeleteFunctionEventInvokeConfig",
		"ListFunctionEventInvokeConfigs", "PutFunctionConcurrency", "GetFunctionConcurrency",
		"DeleteFunctionConcurrency", "AddPermission", "RemovePermission", "GetPolicy",
		"CreateFunctionUrlConfig", "GetFunctionUrlConfig", "UpdateFunctionUrlConfig", "DeleteFunctionUrlConfig",
		"ListFunctionUrlConfigs", "CreateCodeSigningConfig", "UpdateCodeSigningConfig", "GetCodeSigningConfig",
		"DeleteCodeSigningConfig", "ListCodeSigningConfigs", "ListFunctionsByCodeSigningConfig",
		"PutFunctionCodeSigningConfig", "GetFunctionCodeSigningConfig", "DeleteFunctionCodeSigningConfig",
		"GetAccountSettings", "PutFunctionRecursionConfig", "GetFunctionRecursionConfig",
		"PutRuntimeManagementConfig", "GetRuntimeManagementConfig", "PublishLayerVersion", "GetLayerVersion",
		"GetLayerVersionByArn", "ListLayers", "ListLayerVersions", "DeleteLayerVersion",
		"AddLayerVersionPermission", "RemoveLayerVersionPermission", "GetLayerVersionPolicy",
		"PutProvisionedConcurrencyConfig", "GetProvisionedConcurrencyConfig", "ListProvisionedConcurrencyConfigs",
		"DeleteProvisionedConcurrencyConfig",
	}, implemented)
}

// TestLongTailAnswers501: the operations beyond what applications call answer
// 501 on the wire: capacity providers, function scaling configs and durable
// executions.
func TestLongTailAnswers501(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)

	for _, path := range []string{
		"/2025-11-30/capacity-providers",
		"/2025-11-30/functions/fn/function-scaling-config?Qualifier=$LATEST",
		"/2025-12-01/functions/fn/durable-executions",
	} {
		status, _ := c.call(http.MethodGet, path, nil)
		assert.Equal(t, http.StatusNotImplemented, status, path)
	}
}

// TestFunctionLifecycle creates a function, waits out its transition,
// downloads its package, updates it, publishes a version, points an alias at
// it and deletes it.
func TestFunctionLifecycle(t *testing.T) {
	blobs := newTrackedBlobs(t)
	p, c := newProvider(t, time.Hour)
	p.UseBlobs(blobs)

	first := zipOf(t, "return 1")
	created := c.create("fn", first, obj{fieldTags: teamTags})
	assert.Equal(t, "Pending", created["State"])
	assert.Equal(t, "Creating", created["StateReasonCode"])
	assert.NotContains(t, created, "LastUpdateStatus", "CreateFunction leaves out the update status")
	assert.Equal(t, arnPrefix+"fn", created["FunctionArn"])
	assert.Equal(t, "$LATEST", created["Version"])

	c.active("fn")

	got := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/fn", nil)
	assert.Equal(t, teamTags, got[fieldTags])
	assert.Equal(t, "S3", member(t, got, fieldCode)["RepositoryType"])

	status, body := c.download(location(t, got))
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, first, body)

	second := zipOf(t, "return 2")
	updated := c.ok(http.StatusOK, http.MethodPut, functionsPath+"/fn/code", obj{fieldZipFile: second})
	assert.Equal(t, "InProgress", updated["LastUpdateStatus"])
	assert.Equal(t, "Active", updated["State"])

	c.fail(http.StatusConflict, http.MethodPut, functionsPath+"/fn/configuration", obj{fieldTimeout: 9},
		"ResourceConflictException",
		"The operation cannot be performed at this time. An update is in progress for resource: "+arnPrefix+"fn")

	c.active("fn")
	assert.Equal(t, 1, blobs.count(), "the first package went with its last version")

	v1 := c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/versions", obj{fieldDescription: "one"})
	assert.Equal(t, "1", v1["Version"])
	assert.Equal(t, "Active", v1["State"])
	assert.Equal(t, "Successful", v1["LastUpdateStatus"])
	assert.Equal(t, arnPrefix+"fn:1", v1["FunctionArn"])
	assert.Equal(t, "one", v1[fieldDescription])

	again := c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/versions", nil)
	assert.Equal(t, "1", again["Version"], "an unchanged $LATEST publishes no new version")

	alias := c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/aliases",
		obj{fieldName: aliasLive, fieldFunctionVersion: "1"})
	assert.Equal(t, arnPrefix+"fn:live", alias["AliasArn"])
	assert.Empty(t, alias[fieldDescription])

	byAlias := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/fn?Qualifier=live", nil)
	assert.Equal(t, arnPrefix+"fn:live", member(t, byAlias, "Configuration")["FunctionArn"])
	assert.Equal(t, "1", member(t, byAlias, "Configuration")["Version"])

	_, body = c.download(location(t, byAlias))
	require.Equal(t, second, body)

	c.ok(http.StatusOK, http.MethodPut, functionsPath+"/fn/code", obj{fieldZipFile: first})
	c.active("fn")
	assert.Equal(t, 2, blobs.count(), "version 1 keeps the second package")

	versions, ok := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/fn/versions", nil)["Versions"].([]any)
	require.True(t, ok)
	require.Len(t, versions, 2)

	row, ok := versions[0].(obj)
	require.True(t, ok)
	assert.Equal(t, arnPrefix+"fn:$LATEST", row["FunctionArn"])
	assert.NotContains(t, row, "State", "a list leaves out the state")

	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/fn?Qualifier=1", nil)
	assert.Equal(t, 1, blobs.count(), "deleting version 1 removes the package no other version names")

	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/fn", nil)
	assert.Equal(t, 0, blobs.count())

	c.fail(http.StatusNotFound, http.MethodGet, functionsPath+"/fn", nil,
		"ResourceNotFoundException", "Function not found: "+arnPrefix+"fn")

	status, _ = c.download(location(t, got))
	assert.Equal(t, http.StatusNotFound, status, "a deleted package is not served")
}

// TestValidation holds the answers LocalStack's tests pin for requests it
// refuses.
func TestValidation(t *testing.T) {
	_, c := newProvider(t, time.Hour)
	code := zipOf(t, "x")

	base := func(extra obj) obj {
		body := zipBody("v", code)
		maps.Copy(body, extra)

		return body
	}

	c.fail(http.StatusBadRequest, http.MethodPost, functionsPath, base(obj{fieldRole: "r"}), "ValidationException",
		"1 validation error detected: Value 'r' at 'role' failed to satisfy constraint: Member must satisfy regular "+
			`expression pattern: arn:(aws[a-zA-Z-]*)?:iam::\d{12}:role/?[a-zA-Z_0-9+=,.@\-_/]+`)
	c.fail(http.StatusBadRequest, http.MethodPost, functionsPath, base(obj{fieldCode: obj{fieldZipFile: []byte("no")}}),
		"InvalidParameterValueException",
		"Could not unzip uploaded file. Please check your file, then try to upload again.")
	c.fail(http.StatusInternalServerError, http.MethodPost, functionsPath, base(obj{fieldCode: obj{}}),
		"ServiceException", "A ZIP file or S3 bucket is required")
	c.fail(http.StatusBadRequest, http.MethodPost, functionsPath,
		base(obj{fieldArchitectures: []string{"x86_64", "arm64"}}),
		"ValidationException", "1 validation error detected: Value '[x86_64, arm64]' at 'architectures' failed to "+
			"satisfy constraint: Member must have length less than or equal to 1")

	// The message prints the variables in the order the request has them.
	big := strings.Repeat("v", 4100)
	ordered := json.RawMessage(`{"FunctionName":"v","Runtime":"python3.12","Role":"` + role + `","Handler":"h",` +
		`"Code":{"ZipFile":"` + base64.StdEncoding.EncodeToString(code) + `"},` +
		`"Environment":{"Variables":{"Z":"` + big + `","A":"1"}}}`)
	got := c.fail(http.StatusBadRequest, http.MethodPost, functionsPath, ordered, "InvalidParameterValueException",
		"Lambda was unable to configure your environment variables because the environment variables you have "+
			`provided exceeded the 4KB limit. String measured: {"Z":"`+big+`","A":"1"}`)
	assert.Equal(t, "User", got["Type"])

	c.create("v", code, nil)
	c.fail(http.StatusConflict, http.MethodPost, functionsPath, base(nil), "ResourceConflictException",
		"Function already exist: v")

	c.fail(http.StatusBadRequest, http.MethodPost, functionsPath+"/v/aliases",
		obj{fieldName: "1", fieldFunctionVersion: "$LATEST"},
		"ValidationException", "1 validation error detected: Value '1' at 'name' failed to satisfy constraint: "+
			"Member must satisfy regular expression pattern: (?!^[0-9]+$)([a-zA-Z0-9-_]+)")
	c.fail(http.StatusNotFound, http.MethodPost, functionsPath+"/v/aliases",
		obj{fieldName: "a", fieldFunctionVersion: "7"},
		"ResourceNotFoundException", "Function not found: "+arnPrefix+"v:7")
	c.fail(http.StatusNotFound, http.MethodGet, functionsPath+"/v/aliases/none", nil,
		"ResourceNotFoundException", "Cannot find alias arn: "+arnPrefix+"v:none")

	c.fail(http.StatusBadRequest, http.MethodDelete, functionsPath+"/v?Qualifier=$LATEST", nil,
		"InvalidParameterValueException", "$LATEST version cannot be deleted without deleting the function.")

	c.fail(http.StatusPreconditionFailed, http.MethodPut, functionsPath+"/v/configuration",
		obj{"RevisionId": "stale"}, "PreconditionFailedException",
		"The Revision Id provided does not match the latest Revision Id. Call the GetFunction/GetAlias API to "+
			"retrieve the latest Revision Id")

	c.fail(http.StatusBadRequest, http.MethodPost, "/2017-03-31/tags/"+arnPrefix+"v:1", obj{fieldTags: obj{"a": "b"}},
		"InvalidParameterValueException",
		"Tags on function aliases and versions are not supported. Please specify a function ARN.")
	c.fail(http.StatusBadRequest, http.MethodDelete, "/2017-03-31/tags/"+arnPrefix+"v", nil,
		"ValidationException", "1 validation error detected: Value null at 'tagKeys' failed to satisfy constraint: "+
			"Member must not be null")

	// Lambda holds no event source mapping or capacity provider, so the tag
	// calls find none, as LocalStack's test_tag_exceptions pins.
	esm := "arn:aws:lambda:us-east-1:111111111111:event-source-mapping:272040a2-aea1-46be-a0d7-d8a81909eecb"
	c.fail(http.StatusNotFound, http.MethodGet, "/2017-03-31/tags/"+esm, nil,
		"ResourceNotFoundException", "Event source mapping not found: "+esm)

	provider := "arn:aws:lambda:us-east-1:111111111111:capacity-provider:cp-1"
	c.fail(http.StatusNotFound, http.MethodPost, "/2017-03-31/tags/"+provider, obj{fieldTags: obj{"a": "b"}},
		"ResourceNotFoundException", "Capacity provider not found: "+provider)
	c.fail(http.StatusBadRequest, http.MethodPost, "/2017-03-31/tags/"+provider+":alias", obj{fieldTags: obj{"a": "b"}},
		"ValidationException", "1 validation error detected: Value '"+provider+":alias' at 'resource' failed to "+
			"satisfy constraint: Member must satisfy regular expression pattern: "+lambda.TaggableARNPattern)

	c.fail(http.StatusNotFound, http.MethodPost, functionsPath+"/nope/invocations", obj{},
		"ResourceNotFoundException", "Function not found: "+arnPrefix+"nope:$LATEST")
}

// TestTagsBumpRevision: a tag change gives $LATEST a new RevisionId, as
// LocalStack's does.
func TestTagsBumpRevision(t *testing.T) {
	_, c := newProvider(t, time.Hour)
	c.create("t", zipOf(t, "x"), nil)
	before := c.active("t")["RevisionId"]

	c.ok(http.StatusNoContent, http.MethodPost, "/2017-03-31/tags/"+arnPrefix+"t", obj{fieldTags: obj{"k": "v"}})
	assert.NotEqual(t, before, c.active("t")["RevisionId"])

	tags := c.ok(http.StatusOK, http.MethodGet, "/2017-03-31/tags/"+arnPrefix+"t", nil)
	assert.Equal(t, obj{"k": "v"}, tags[fieldTags])

	c.ok(http.StatusNoContent, http.MethodDelete, "/2017-03-31/tags/"+arnPrefix+"t?tagKeys=k", nil)
	assert.Equal(t, obj{}, c.ok(http.StatusOK, http.MethodGet, "/2017-03-31/tags/"+arnPrefix+"t", nil)[fieldTags])
}
