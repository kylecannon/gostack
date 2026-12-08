package lambda_test

import (
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestListsRefuseMaxItemsOutsideItsBounds: every list operation refuses a
// MaxItems outside the model's MaxListItems, 1 to 10000, before it pages.
// A MaxItems of -1 indexed past the start of the list, and 0 answered an
// empty page whose NextMarker named the first item, so a paginating client
// never ended.
func TestListsRefuseMaxItemsOutsideItsBounds(t *testing.T) {
	_, c := newProvider(t, time.Hour)
	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/aliases",
		obj{fieldName: aliasLive, fieldFunctionVersion: "$LATEST"})

	paths := []string{functionsPath, functionsPath + "/fn/versions", functionsPath + "/fn/aliases"}

	for _, path := range paths {
		for value, rule := range map[string]string{
			"-1":    "greater than or equal to 1",
			"0":     "greater than or equal to 1",
			"10001": "less than or equal to 10000",
		} {
			c.fail(http.StatusBadRequest, http.MethodGet, path+"?MaxItems="+value, nil, "ValidationException",
				"1 validation error detected: Value '"+value+"' at 'maxItems' failed to satisfy constraint: "+
					"Member must have value "+rule)
		}

		for _, value := range []string{"1", "10000"} {
			c.ok(http.StatusOK, http.MethodGet, path+"?MaxItems="+value, nil)
		}
	}

	c.fail(http.StatusBadRequest, http.MethodGet, functionsPath+"?FunctionVersion=x&MaxItems=0", nil,
		"ValidationException", "2 validation errors detected: Value 'x' at 'functionVersion' failed to satisfy "+
			"constraint: Member must satisfy enum value set: [ALL]; Value '0' at 'maxItems' failed to satisfy "+
			"constraint: Member must have value greater than or equal to 1")
}

// TestListsPageWithMaxItemsOne walks a listing one item at a time to its end.
func TestListsPageWithMaxItemsOne(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	for _, name := range []string{"a", "b", "c"} {
		c.create(name, zipOf(t, name), nil)
	}

	var names []any

	path := functionsPath + "?MaxItems=1"

	for range 4 {
		page := c.ok(http.StatusOK, http.MethodGet, path, nil)

		functions, ok := page["Functions"].([]any)
		require.True(t, ok)
		require.Len(t, functions, 1)

		names = append(names, functions[0].(obj)[fieldFunctionName]) //nolint:forcetypeassert // a list of objects

		next, more := page["NextMarker"].(string)
		if !more {
			break
		}

		path = functionsPath + "?MaxItems=1&Marker=" + next
	}

	assert.Equal(t, []any{"a", "b", "c"}, names)
}

// TestListFunctionsAnswersAtMost50: a MaxItems above 50 still answers 50
// functions and a marker to the rest, as the model documents ListFunctions.
func TestListFunctionsAnswersAtMost50(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	for i := range 51 {
		c.create(fmt.Sprintf("fn%02d", i), zipOf(t, "x"), nil)
	}

	page := c.ok(http.StatusOK, http.MethodGet, functionsPath+"?MaxItems=100", nil)

	functions, ok := page["Functions"].([]any)
	require.True(t, ok)
	assert.Len(t, functions, 50)
	assert.NotEmpty(t, page["NextMarker"])
}

// TestListVersionsByFunctionAnswersAtMost50: $LATEST and 50 published
// versions at MaxItems 100 answer 50 and a marker to the last, as the model
// documents ListVersionsByFunction.
func TestListVersionsByFunctionAnswersAtMost50(t *testing.T) {
	_, c := newProvider(t, time.Hour)
	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	for i := range 50 {
		c.ok(http.StatusOK, http.MethodPut, functionsPath+"/fn/configuration", obj{fieldDescription: strconv.Itoa(i)})
		c.active("fn")
		c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/versions", nil)
	}

	page := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/fn/versions?MaxItems=100", nil)

	versions, ok := page["Versions"].([]any)
	require.True(t, ok)
	assert.Len(t, versions, 50)
	assert.NotEmpty(t, page["NextMarker"])
}

// TestGetFunctionConfigurationResolvesAnAlias: a Qualifier that names an
// alias answers the configuration of the version the alias points at, with
// the alias's ARN, as AWS documents; LocalStack answers 404.
func TestGetFunctionConfigurationResolvesAnAlias(t *testing.T) {
	_, c := newProvider(t, time.Hour)
	c.create("fn", zipOf(t, "x"), obj{fieldDescription: "first"})
	c.active("fn")
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/versions", nil)
	c.ok(http.StatusOK, http.MethodPut, functionsPath+"/fn/configuration", obj{fieldDescription: "second"})
	c.active("fn")
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/aliases",
		obj{fieldName: aliasLive, fieldFunctionVersion: "1"})

	got := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/fn/configuration?Qualifier=live", nil)
	assert.Equal(t, arnPrefix+"fn:live", got["FunctionArn"])
	assert.Equal(t, "1", got["Version"])
	assert.Equal(t, "first", got[fieldDescription])

	byARN := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/"+arnPrefix+"fn:live/configuration", nil)
	assert.Equal(t, got, byARN)

	latest := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/fn/configuration", nil)
	assert.Equal(t, arnPrefix+"fn", latest["FunctionArn"])
	assert.Equal(t, "second", latest[fieldDescription])

	c.fail(http.StatusNotFound, http.MethodGet, functionsPath+"/fn/configuration?Qualifier=gone", nil,
		"ResourceNotFoundException", "Function not found: "+arnPrefix+"fn:gone")
	c.fail(http.StatusNotFound, http.MethodGet, functionsPath+"/fn/configuration?Qualifier=7", nil,
		"ResourceNotFoundException", "Function not found: "+arnPrefix+"fn:7")
}

// TestAliasTakesAWeightOfOne: AdditionalVersionWeights takes a weight up to
// and including 1.0, the model's Weight maximum; LocalStack refuses 1.0.
func TestAliasTakesAWeightOfOne(t *testing.T) {
	_, c := newProvider(t, time.Hour)
	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/versions", nil)
	c.ok(http.StatusOK, http.MethodPut, functionsPath+"/fn/configuration", obj{fieldDescription: "two"})
	c.active("fn")
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/versions", nil)

	routed := func(w float64) obj {
		return obj{
			fieldName: aliasLive, fieldFunctionVersion: "2",
			"RoutingConfig": obj{"AdditionalVersionWeights": obj{"1": w}},
		}
	}

	alias := c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/aliases", routed(1.0))
	assert.Equal(t, obj{"1": 1.0}, member(t, member(t, alias, "RoutingConfig"), "AdditionalVersionWeights"))

	c.fail(http.StatusBadRequest, http.MethodPut, functionsPath+"/fn/aliases/live", routed(1.5),
		"ValidationException", "1 validation error detected: Value '{1=1.5}' at "+
			"'routingConfig.additionalVersionWeights' failed to satisfy constraint: Map value must satisfy "+
			"constraint: [Member must have value less than or equal to 1.0, Member must have value greater than "+
			"or equal to 0.0, Member must not be null]")
}

// TestListFunctionsMasterRegion: MasterRegion lists the Lambda@Edge replicas
// of functions mastered in that region, of which gostack keeps none, so the
// list is empty however many functions there are; one outside the model's
// pattern is refused.
func TestListFunctionsMasterRegion(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)

	for _, region := range []string{"us-east-1", "ALL", "us-gov-west-1"} {
		got := c.ok(http.StatusOK, http.MethodGet, functionsPath+"?FunctionVersion=ALL&MasterRegion="+region, nil)
		assert.Equal(t, []any{}, got["Functions"], region)
		assert.NotContains(t, got, "NextMarker", region)
	}

	// Without FunctionVersion ALL, which AWS documents MasterRegion with and
	// which is not verified against AWS, it answers the same.
	got := c.ok(http.StatusOK, http.MethodGet, functionsPath+"?MasterRegion=us-east-1", nil)
	assert.Equal(t, []any{}, got["Functions"], "without FunctionVersion")

	all := c.ok(http.StatusOK, http.MethodGet, functionsPath+"?FunctionVersion=ALL", nil)
	assert.Len(t, all["Functions"], 1, "without MasterRegion the function is listed")

	c.fail(http.StatusBadRequest, http.MethodGet, functionsPath+"?FunctionVersion=ALL&MasterRegion=moon", nil,
		"ValidationException", "1 validation error detected: Value 'moon' at 'masterRegion' failed to satisfy "+
			`constraint: Member must satisfy regular expression pattern: ALL|[a-z]{2}(-gov)?-[a-z]+-\d{1}`)
}

// TestEphemeralStorageBounds: CreateFunction and UpdateFunctionConfiguration
// take an ephemeral storage size from 512 to 10240 MiB and refuse one
// outside, as AWS words a member constraint.
func TestEphemeralStorageBounds(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	created := c.create("fn", zipOf(t, "x"), obj{fieldEphemeral: obj{fieldSize: 10240}})
	assert.Equal(t, obj{fieldSize: 10240.0}, member(t, created, fieldEphemeral))
	c.active("fn")

	tests := []struct {
		name string
		give int
		want string
	}{
		{name: "below", give: 511, want: "Member must have value greater than or equal to 512"},
		{name: "above", give: 10241, want: "Member must have value less than or equal to 10240"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := "1 validation error detected: Value '" + strconv.Itoa(tt.give) + "' at 'ephemeralStorage.size' " +
				"failed to satisfy constraint: " + tt.want

			body := zipBody("other", zipOf(t, "x"))
			body[fieldEphemeral] = obj{fieldSize: tt.give}
			c.fail(http.StatusBadRequest, http.MethodPost, functionsPath, body, "ValidationException", msg)

			c.fail(http.StatusBadRequest, http.MethodPut, functionsPath+"/fn/configuration",
				obj{fieldEphemeral: obj{fieldSize: tt.give}}, "ValidationException", msg)
		})
	}

	updated := c.ok(http.StatusOK, http.MethodPut, functionsPath+"/fn/configuration",
		obj{fieldEphemeral: obj{fieldSize: 512}})
	assert.Equal(t, obj{fieldSize: 512.0}, member(t, updated, fieldEphemeral))
}
