package lambda_test

import (
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cscPath is the path of the code signing configurations.
const cscPath = "/2020-04-22/code-signing-configs"

// TestCodeSigningConfigs creates, changes, lists and deletes a code signing
// configuration, and puts it on a function and takes it off.
func TestCodeSigningConfigs(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	publishers := obj{"SigningProfileVersionArns": []string{"arn:aws:signer:us-east-1:000000000000:/signing-profiles/p"}}
	created := member(t, c.ok(http.StatusCreated, http.MethodPost, cscPath,
		obj{"AllowedPublishers": publishers, fieldDescription: "signed"}), "CodeSigningConfig")
	arn, _ := created["CodeSigningConfigArn"].(string)
	assert.Regexp(t, `^arn:aws:lambda:us-east-1:000000000000:code-signing-config:csc-[0-9a-f]{17}$`, arn)
	assert.Equal(t, "signed", created[fieldDescription])

	escaped := url.PathEscape(arn)
	updated := member(t, c.ok(http.StatusOK, http.MethodPut, cscPath+"/"+escaped,
		obj{fieldDescription: "changed"}), "CodeSigningConfig")
	assert.Equal(t, "changed", updated[fieldDescription])
	assert.Equal(t, created["AllowedPublishers"], updated["AllowedPublishers"], "what is not given is kept")

	listed, _ := c.ok(http.StatusOK, http.MethodGet, cscPath, nil)["CodeSigningConfigs"].([]any)
	require.Len(t, listed, 1)

	missing := "arn:aws:lambda:us-east-1:000000000000:code-signing-config:csc-00000000000000000"
	c.fail(http.StatusNotFound, http.MethodGet, cscPath+"/"+url.PathEscape(missing), nil,
		"ResourceNotFoundException", "The Lambda code signing configuration "+missing+" can not be found.")

	c.create("fn", zipOf(t, "x"), nil)

	fnPath := "/2020-06-30/functions/fn/code-signing-config"
	c.fail(http.StatusNotFound, http.MethodPut, fnPath, obj{"CodeSigningConfigArn": missing},
		"CodeSigningConfigNotFoundException", "The code signing configuration cannot be found. Check that the "+
			"provided configuration is not deleted: "+missing+".")

	put := c.ok(http.StatusOK, http.MethodPut, fnPath, obj{"CodeSigningConfigArn": arn})
	assert.Equal(t, arn, put["CodeSigningConfigArn"])
	assert.Equal(t, arn, c.ok(http.StatusOK, http.MethodGet, fnPath, nil)["CodeSigningConfigArn"])

	using := c.ok(http.StatusOK, http.MethodGet, cscPath+"/"+escaped+"/functions", nil)
	assert.Equal(t, []any{arnPrefix + "fn"}, using["FunctionArns"])

	c.ok(http.StatusNoContent, http.MethodDelete, fnPath, nil)
	assert.Empty(t, c.ok(http.StatusOK, http.MethodGet, fnPath, nil)["CodeSigningConfigArn"])

	c.ok(http.StatusNoContent, http.MethodDelete, cscPath+"/"+escaped, nil)
	assert.Empty(t, c.ok(http.StatusOK, http.MethodGet, cscPath, nil)["CodeSigningConfigs"])
}

// TestRecursionAndRuntimeManagement puts and reads a function's recursion
// and runtime management configurations, with their defaults.
func TestRecursionAndRuntimeManagement(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)

	recursion := "/2024-08-31/functions/fn/recursion-config"
	assert.Equal(t, "Terminate", c.ok(http.StatusOK, http.MethodGet, recursion, nil)["RecursiveLoop"])
	c.fail(http.StatusBadRequest, http.MethodPut, recursion, obj{"RecursiveLoop": "Never"},
		"ValidationException", "1 validation error detected: Value 'Never' at 'recursiveLoop' failed to "+
			"satisfy constraint: Member must satisfy enum value set: [Terminate, Allow]")
	c.ok(http.StatusOK, http.MethodPut, recursion, obj{"RecursiveLoop": "Allow"})
	assert.Equal(t, "Allow", c.ok(http.StatusOK, http.MethodGet, recursion, nil)["RecursiveLoop"])

	runtime := "/2021-07-20/functions/fn/runtime-management-config"
	got := c.ok(http.StatusOK, http.MethodGet, runtime, nil)
	assert.Equal(t, "Auto", got["UpdateRuntimeOn"])
	assert.Equal(t, arnPrefix+"fn:$LATEST", got["FunctionArn"])

	version := "arn:aws:lambda:us-east-1::runtime:abc"
	c.ok(http.StatusOK, http.MethodPut, runtime, obj{"UpdateRuntimeOn": "Manual", "RuntimeVersionArn": version})

	got = c.ok(http.StatusOK, http.MethodGet, runtime, nil)
	assert.Equal(t, "Manual", got["UpdateRuntimeOn"])
	assert.Equal(t, version, got["RuntimeVersionArn"])

	c.fail(http.StatusNotFound, http.MethodGet, "/2021-07-20/functions/nofn/runtime-management-config", nil,
		"ResourceNotFoundException", "Function not found: "+arnPrefix+"nofn:$LATEST")
}

// TestSnapStartStored: SnapStart is kept on $LATEST with optimization Off and
// turned On for the versions published from it, as AWS reports a SnapStart
// function; a runtime without SnapStart is refused.
func TestSnapStartStored(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	created := c.create("fn", zipOf(t, "x"), obj{
		fieldRuntime: "java21", fieldSnapStart: obj{fieldApplyOn: applyPublished},
	})
	assert.Equal(t, obj{fieldApplyOn: applyPublished, fieldOptimization: "Off"}, member(t, created, fieldSnapStart))
	c.active("fn")

	published := c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/versions", nil)
	assert.Equal(t, obj{fieldApplyOn: applyPublished, fieldOptimization: "On"},
		member(t, published, fieldSnapStart))

	got := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/fn/configuration?Qualifier=1", nil)
	assert.Equal(t, "On", member(t, got, fieldSnapStart)[fieldOptimization])

	off := c.ok(http.StatusOK, http.MethodPut, functionsPath+"/fn/configuration",
		obj{fieldSnapStart: obj{fieldApplyOn: "None"}})
	assert.Equal(t, obj{fieldApplyOn: "None", fieldOptimization: "Off"}, member(t, off, fieldSnapStart))

	c.fail(http.StatusBadRequest, http.MethodPost, functionsPath, obj{
		fieldFunctionName: "py", fieldRuntime: "python3.9", fieldRole: role, fieldHandler: handlerIndex,
		fieldCode: obj{fieldZipFile: zipOf(t, "x")}, fieldSnapStart: obj{fieldApplyOn: applyPublished},
	}, "InvalidParameterValueException", "python3.9 is not supported for SnapStart enabled functions.")
}

// TestAccountSettings counts the region's functions, their packages and its
// layers', and takes reserved concurrency from the unreserved executions.
func TestAccountSettings(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	settingsPath := "/2016-08-19/account-settings"
	empty := c.ok(http.StatusOK, http.MethodGet, settingsPath, nil)
	assert.InDelta(t, 1000, member(t, empty, "AccountLimit")["UnreservedConcurrentExecutions"], 0)
	assert.InDelta(t, 0, member(t, empty, "AccountUsage")["FunctionCount"], 0)

	code := zipOf(t, "x")
	layer := zipFiles(t, "a", "1")
	c.create("fn", code, nil)
	c.publishLayer("lib", layer)
	c.ok(http.StatusOK, http.MethodPut, "/2017-10-31/functions/fn/concurrency",
		obj{"ReservedConcurrentExecutions": 7})

	got := c.ok(http.StatusOK, http.MethodGet, settingsPath, nil)
	assert.InDelta(t, 993, member(t, got, "AccountLimit")["UnreservedConcurrentExecutions"], 0)
	assert.InDelta(t, 1, member(t, got, "AccountUsage")["FunctionCount"], 0)
	assert.InDelta(t, len(code)+len(layer), member(t, got, "AccountUsage")["TotalCodeSize"], 0)
}
