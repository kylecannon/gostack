package lambda_test

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// layersPath is the path of the layer operations.
const layersPath = "/2018-10-31/layers"

// layerPrefix is the ARN of a layer in the default account and region.
const layerPrefix = "arn:aws:lambda:us-east-1:000000000000:layer:"

// zipFiles is a zip archive holding each name with its body.
func zipFiles(t testing.TB, files ...string) []byte {
	t.Helper()

	var buf bytes.Buffer

	z := zip.NewWriter(&buf)

	for i := 0; i+1 < len(files); i += 2 {
		w, err := z.Create(files[i])
		require.NoError(t, err)
		_, err = w.Write([]byte(files[i+1]))
		require.NoError(t, err)
	}

	require.NoError(t, z.Close())

	return buf.Bytes()
}

// publishLayer publishes a version of the layer name holding code.
func (c *client) publishLayer(name string, code []byte) obj {
	c.t.Helper()

	return c.ok(http.StatusCreated, http.MethodPost, layersPath+"/"+name+"/versions", layerPublish(code))
}

// layerPublish is the PublishLayerVersion body of a version holding code.
func layerPublish(code []byte) obj {
	return obj{"Content": obj{fieldZipFile: code}, "CompatibleRuntimes": []string{runtimePython}}
}

// arnOf is the LayerVersionArn of a published layer version.
func arnOf(t testing.TB, published obj) string {
	t.Helper()

	arn, ok := published["LayerVersionArn"].(string)
	require.True(t, ok, "%v", published)

	return arn
}

// TestLayerVersions publishes, reads, lists and deletes layer versions, by
// name and by ARN.
func TestLayerVersions(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	code := zipFiles(t, "python/lib.py", "X = 1")
	first := c.publishLayer("lib", code)
	assert.Equal(t, layerPrefix+"lib", first["LayerArn"])
	assert.Equal(t, layerPrefix+"lib:1", first["LayerVersionArn"])
	assert.InDelta(t, 1, first["Version"], 0)
	assert.Equal(t, []any{runtimePython}, first["CompatibleRuntimes"])

	content := member(t, first, "Content")
	assert.InDelta(t, len(code), content["CodeSize"], 0)

	location, _ := content["Location"].(string)
	status, got := c.download(location)
	require.Equal(t, http.StatusOK, status)
	assert.Equal(t, code, got)

	second := c.publishLayer("lib", zipFiles(t, "python/lib.py", "X = 2"))
	assert.Equal(t, layerPrefix+"lib:2", second["LayerVersionArn"])

	byName := c.ok(http.StatusOK, http.MethodGet, layersPath+"/lib/versions/1", nil)
	assert.Equal(t, first["LayerVersionArn"], byName["LayerVersionArn"])

	byARN := c.ok(http.StatusOK, http.MethodGet, layersPath+"/"+url.PathEscape(layerPrefix+"lib")+"/versions/2", nil)
	assert.Equal(t, second["LayerVersionArn"], byARN["LayerVersionArn"])

	found := c.ok(http.StatusOK, http.MethodGet,
		layersPath+"?find=LayerVersion&Arn="+url.QueryEscape(layerPrefix+"lib:2"), nil)
	assert.Equal(t, second["LayerVersionArn"], found["LayerVersionArn"])

	c.fail(http.StatusBadRequest, http.MethodGet, layersPath+"/lib/versions/0", nil,
		"InvalidParameterValueException", "Layer Version Cannot be less than 1")
	c.fail(http.StatusNotFound, http.MethodGet, layersPath+"/lib/versions/9", nil,
		"ResourceNotFoundException", "The resource you requested does not exist.")

	versions, _ := c.ok(http.StatusOK, http.MethodGet, layersPath+"/lib/versions", nil)["LayerVersions"].([]any)
	require.Len(t, versions, 2)
	newest, _ := versions[0].(obj)
	assert.Equal(t, layerPrefix+"lib:2", newest["LayerVersionArn"], "newest first")

	layers, _ := c.ok(http.StatusOK, http.MethodGet, layersPath, nil)[fieldLayers].([]any)
	require.Len(t, layers, 1)
	only, _ := layers[0].(obj)
	assert.Equal(t, layerPrefix+"lib:2", member(t, only, "LatestMatchingVersion")["LayerVersionArn"])

	c.ok(http.StatusNoContent, http.MethodDelete, layersPath+"/lib/versions/2", nil)
	c.ok(http.StatusNoContent, http.MethodDelete, layersPath+"/lib/versions/2", nil)
	c.fail(http.StatusNotFound, http.MethodGet, layersPath+"/lib/versions/2", nil,
		"ResourceNotFoundException", "The resource you requested does not exist.")

	again := c.publishLayer("lib", code)
	assert.Equal(t, layerPrefix+"lib:3", again["LayerVersionArn"], "a deleted version's number is not reused")
}

// layerGrant is an AddLayerVersionPermission body that lets every account
// read the version.
func layerGrant(sid string) obj {
	return obj{"StatementId": sid, fieldAction: "lambda:GetLayerVersion", "Principal": "*"}
}

// TestLayerPolicySnapshotRace grants and revokes a layer version's permission
// while snapshots are written: under -race it fails when a snapshot encodes a
// layer version a permission call writes.
func TestLayerPolicySnapshotRace(t *testing.T) {
	p, c := newProvider(t, time.Hour)

	c.publishLayer("lib", zipFiles(t, "a", "1"))
	policyPath := layersPath + "/lib/versions/1/policy"

	const rounds = 30

	var wg sync.WaitGroup

	wg.Go(func() {
		for range rounds {
			c.call(http.MethodPost, policyPath, layerGrant("all"))
			c.call(http.MethodDelete, policyPath+"/all", nil)
		}
	})

	wg.Go(func() {
		for range rounds {
			assert.NoError(t, p.Snapshot(io.Discard))
		}
	})

	wg.Wait()
}

// TestLayerVersionPolicy grants, reads and revokes a layer version's
// permissions, with the revision check.
func TestLayerVersionPolicy(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	c.publishLayer("lib", zipFiles(t, "a", "1"))
	policyPath := layersPath + "/lib/versions/1/policy"

	c.fail(http.StatusNotFound, http.MethodGet, policyPath, nil,
		"ResourceNotFoundException", "No policy is associated with the given resource.")

	added := c.ok(http.StatusCreated, http.MethodPost, policyPath,
		layerGrant("all"))
	statement, _ := added["Statement"].(string)
	assert.JSONEq(t, `{"Sid":"all","Effect":"Allow","Principal":"*","Action":"lambda:GetLayerVersion",`+
		`"Resource":"`+layerPrefix+`lib:1"}`, statement)
	assert.Contains(t, added["Statement"], `"Sid": "all"`, "written as Python's json.dumps writes it")

	c.fail(http.StatusConflict, http.MethodPost, policyPath,
		layerGrant("all"),
		"ResourceConflictException", "The statement id (all) provided already exists. Please provide a new "+
			"statement id, or remove the existing statement.")
	c.fail(http.StatusPreconditionFailed, http.MethodPost, policyPath+"?RevisionId=stale",
		layerGrant("other"),
		"PreconditionFailedException", "The Revision Id provided does not match the latest Revision Id. "+
			"Call the GetLayerPolicy API to retrieve the latest Revision Id")

	policy := c.ok(http.StatusOK, http.MethodGet, policyPath, nil)
	assert.Equal(t, added["RevisionId"], policy["RevisionId"])
	assert.Contains(t, policy["Policy"], `"Statement": [{"Sid": "all"`)

	c.ok(http.StatusNoContent, http.MethodDelete, policyPath+"/all", nil)
	c.fail(http.StatusNotFound, http.MethodDelete, policyPath+"/all", nil,
		"ResourceNotFoundException", "Statement all is not found in resource policy.")
}

// TestFunctionLayers attaches layers to a function, answers them in its
// configuration, refuses what LocalStack refuses, and takes them off with an
// empty list.
func TestFunctionLayers(t *testing.T) {
	_, c := newProvider(t, time.Hour)

	one := c.publishLayer("one", zipFiles(t, "a", "1"))
	two := c.publishLayer("two", zipFiles(t, "b", "22"))

	created := c.create("fn", zipOf(t, "x"), obj{fieldLayers: []string{
		arnOf(t, one), arnOf(t, two),
	}})
	assert.Equal(t, []any{
		obj{"Arn": one["LayerVersionArn"], "CodeSize": member(t, one, "Content")["CodeSize"]},
		obj{"Arn": two["LayerVersionArn"], "CodeSize": member(t, two, "Content")["CodeSize"]},
	}, created["Layers"])

	missing := layerPrefix + "nope:1"
	c.fail(http.StatusBadRequest, http.MethodPost, functionsPath, func() obj {
		body := zipBody("other", zipOf(t, "x"))
		body[fieldLayers] = []string{missing}

		return body
	}(), "InvalidParameterValueException", "Layer version "+missing+" does not exist.")

	c.fail(http.StatusBadRequest, http.MethodPost, functionsPath, func() obj {
		body := zipBody("other", zipOf(t, "x"))
		body[fieldLayers] = []string{layerPrefix + "one:1", layerPrefix + "one:1"}

		return body
	}(), "InvalidParameterValueException", "Two different versions of the same layer are not allowed to be "+
		"referenced in the same function. "+layerPrefix+"one:1 and "+layerPrefix+"one:1 are versions of the "+
		"same layer.")

	c.active("fn")

	updated := c.ok(http.StatusOK, http.MethodPut, functionsPath+"/fn/configuration", obj{fieldLayers: []string{}})
	assert.NotContains(t, updated, fieldLayers, "an empty list takes every layer off")
}

// TestLayerPackageLifetime: deleting a layer version a function names keeps
// its package for the function; deleting one nothing names removes it, and a
// reset removes what is left.
func TestLayerPackageLifetime(t *testing.T) {
	blobs := newTrackedBlobs(t)
	p, c := newProvider(t, time.Hour)
	p.UseBlobs(blobs)

	used := c.publishLayer("used", zipFiles(t, "a", "1"))
	c.publishLayer("free", zipFiles(t, "b", "2"))
	c.create("fn", zipOf(t, "x"), obj{fieldLayers: []string{arnOf(t, used)}})
	require.Equal(t, 3, blobs.count())

	c.ok(http.StatusNoContent, http.MethodDelete, layersPath+"/free/versions/1", nil)
	assert.Equal(t, 2, blobs.count(), "a package nothing names is removed")

	c.ok(http.StatusNoContent, http.MethodDelete, layersPath+"/used/versions/1", nil)
	assert.Equal(t, 2, blobs.count(), "the function still names the package")

	p.Reset("", "")
	assert.Zero(t, blobs.count())
}

// TestLayerPackageGoesWithItsLastFunction: a deleted layer version's package
// a function kept is removed with the last function version that names it,
// whichever way that version goes: a function deleted, a version deleted, or
// an update that takes the layer off.
func TestLayerPackageGoesWithItsLastFunction(t *testing.T) {
	blobs := newTrackedBlobs(t)
	p, c := newProvider(t, time.Hour)
	p.UseBlobs(blobs)

	c.publishLayer("lib", zipFiles(t, "a", "1"))
	c.publishLayer("other", zipFiles(t, "b", "2"))
	c.ok(http.StatusNoContent, http.MethodDelete, layersPath+"/lib/versions/1", nil)
	c.ok(http.StatusNoContent, http.MethodDelete, layersPath+"/other/versions/1", nil)
	require.Zero(t, blobs.count(), "no function names either package yet")

	layer := arnOf(t, c.publishLayer("lib", zipFiles(t, "a", "1")))
	other := arnOf(t, c.publishLayer("other", zipFiles(t, "b", "2")))

	// Deleting the function.
	c.create("gone", zipOf(t, "x"), obj{fieldLayers: []string{layer}})
	c.ok(http.StatusNoContent, http.MethodDelete, layersPath+"/lib/versions/2", nil)
	require.Equal(t, 3, blobs.count(), "the function keeps the deleted layer's package")
	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/gone", nil)
	assert.Equal(t, 1, blobs.count(), "the function's code and the layer's package are gone")

	// Deleting the last version that names it; $LATEST no longer does.
	c.create("versioned", zipOf(t, "y"), obj{fieldLayers: []string{other}})
	c.active("versioned")
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/versioned/versions", nil)
	c.ok(http.StatusOK, http.MethodPut, functionsPath+"/versioned/configuration", obj{fieldLayers: []string{}})
	c.active("versioned")
	c.ok(http.StatusNoContent, http.MethodDelete, layersPath+"/other/versions/2", nil)
	require.Equal(t, 2, blobs.count(), "version 1 keeps the package")
	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/versioned?Qualifier=1", nil)
	assert.Equal(t, 1, blobs.count(), "the function's code is left, the layer's package is gone")

	// An update that takes the layer off.
	third := arnOf(t, c.publishLayer("third", zipFiles(t, "c", "3")))
	c.create("updated", zipOf(t, "z"), obj{fieldLayers: []string{third}})
	c.active("updated")
	c.ok(http.StatusNoContent, http.MethodDelete, layersPath+"/third/versions/1", nil)
	require.Equal(t, 3, blobs.count())
	c.ok(http.StatusOK, http.MethodPut, functionsPath+"/updated/configuration", obj{fieldLayers: []string{}})
	assert.Equal(t, 2, blobs.count(), "the two functions' code is left")
}

// TestDeleteFunctionWithoutLayersTakesNoTransfer: deleting a function that
// names no layer releases no layer package, so it never takes the transfer
// lock for writing to look for one: it ends while another call holds the
// lock for reading, as every ordinary write does.
func TestDeleteFunctionWithoutLayersTakesNoTransfer(t *testing.T) {
	p, c := newProvider(t, time.Hour)

	layer := arnOf(t, c.publishLayer("lib", zipFiles(t, "a", "1")))
	c.create("plain", zipOf(t, "x"), nil)
	c.create("layered", zipOf(t, "y"), obj{fieldLayers: []string{layer}})

	release := lambda.ReadTransfer(p)
	t.Cleanup(release)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, c.url+functionsPath+"/plain", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/lambda/aws4_request, "+
		"SignedHeaders=host, Signature=x")

	answered := make(chan int, 1)

	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			answered <- 0

			return
		}

		_ = resp.Body.Close()
		answered <- resp.StatusCode
	}()

	// The wait is a guard against a hang: a delete that took the transfer
	// lock for writing would wait for release, which runs only after it.
	select {
	case status := <-answered:
		assert.Equal(t, http.StatusNoContent, status)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "a guard against a hang: DeleteFunction of a function with no layers waited for "+
			"the transfer lock")
	}

	release()
	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/layered", nil)
}

// TestLayersMountAtOpt: an invocation unpacks the function's layers into
// /opt in the order it names them, then its code into /var/task.
func TestLayersMountAtOpt(t *testing.T) {
	fake := newFakeEngine()
	fake.recordCopies = true
	_, c := newInvoker(t, fake, time.Hour)

	one := c.publishLayer("one", zipFiles(t, "python/shared.py", "one", "python/a.py", "a"))
	two := c.publishLayer("two", zipFiles(t, "python/shared.py", "two"))

	c.create("fn", zipOf(t, "x"), obj{fieldLayers: []string{
		arnOf(t, one), arnOf(t, two),
	}})
	c.active("fn")

	got := c.invoke("fn", `{}`)
	require.Equal(t, http.StatusOK, got.status, got.body)

	var files []fakeCopy

	for _, f := range fake.copied() {
		if strings.HasPrefix(f.path, "/opt/") || strings.HasPrefix(f.path, "/var/task/") {
			files = append(files, f)
		}
	}

	assert.Equal(t, []fakeCopy{
		{path: "/opt/python/shared.py", body: "one"},
		{path: "/opt/python/a.py", body: "a"},
		{path: "/opt/python/shared.py", body: "two"},
		{path: "/var/task/index.py", body: "x"},
	}, files)
}
