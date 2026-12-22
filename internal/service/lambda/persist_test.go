package lambda_test

import (
	"bytes"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lambdaName is the name the engine keys Lambda's state by.
const lambdaName = "lambda"

// Test_Restore_loadsVersion1 restores testdata/snapshot-v1.json, the frozen
// fixture of snapshot version 1, and saves it back to the same bytes. The file
// is never edited: a change that fails this test changes the format, so it
// raises snapshotVersion and adds a fixture of the new version.
func Test_Restore_loadsVersion1(t *testing.T) {
	saved, err := os.ReadFile("testdata/snapshot-v1.json")
	require.NoError(t, err)

	p := lambda.New(func() lambda.Settings { return lambda.Settings{} }, func(string) {})
	lambda.SetTransitionDelay(p, time.Hour)
	t.Cleanup(func() { p.Close(t.Context()) })

	require.Equal(t, 1, p.SnapshotVersion())
	require.NoError(t, p.Restore(bytes.NewReader(saved)))

	var again bytes.Buffer
	require.NoError(t, p.Snapshot(&again))
	require.Equal(t, string(saved), again.String())
}

// Test_Restore_loadsVersion1Extras does the same for
// testdata/snapshot-v1-extras.json, the version 1 fixture that also holds the
// event source mappings added after the frozen file: an enabled one, whose
// poller has not started, and a disabled one.
func Test_Restore_loadsVersion1Extras(t *testing.T) {
	saved, err := os.ReadFile("testdata/snapshot-v1-extras.json")
	require.NoError(t, err)

	p := lambda.New(func() lambda.Settings { return lambda.Settings{} }, func(string) {})
	lambda.SetTransitionDelay(p, time.Hour)
	t.Cleanup(func() { p.Close(t.Context()) })

	require.NoError(t, p.Restore(bytes.NewReader(saved)))

	var again bytes.Buffer
	require.NoError(t, p.Snapshot(&again))
	require.Equal(t, string(saved), again.String())
}

// TestRestoredTransitionsEnd: a version the snapshot caught Pending or
// InProgress has its transition armed again by a restore, and turns Active and
// Successful when it ends.
func TestRestoredTransitionsEnd(t *testing.T) {
	saved, err := os.ReadFile("testdata/snapshot-v1.json")
	require.NoError(t, err)

	p, c := newProvider(t, time.Hour)
	require.NoError(t, p.Restore(bytes.NewReader(saved)))

	c.active("imgfn")
	c.active("zipfn")
}

// TestRestoredTransitionsRefuseUpdates: a version restored in transition
// refuses a change until it ends, as a live one does.
func TestRestoredTransitionsRefuseUpdates(t *testing.T) {
	saved, err := os.ReadFile("testdata/snapshot-v1.json")
	require.NoError(t, err)

	p, c := newProvider(t, time.Hour)
	require.NoError(t, p.Restore(bytes.NewReader(saved)))

	for _, name := range []string{"imgfn", "zipfn"} {
		c.fail(http.StatusConflict, http.MethodPut, functionsPath+"/"+name+"/configuration", obj{fieldTimeout: 9},
			"ResourceConflictException", "The operation cannot be performed at this time. An update is in progress "+
				"for resource: "+arnPrefix+name)
	}
}

// TestRestoreRefusesABrokenSnapshot:a snapshot that does not hold valid
// state leaves Lambda empty.
func TestRestoreRefusesABrokenSnapshot(t *testing.T) {
	saved, err := os.ReadFile("testdata/snapshot-v1.json")
	require.NoError(t, err)

	for name, broken := range map[string]string{
		"not json":     "{",
		"version 2":    strings.Replace(string(saved), `"v":1`, `"v":2`, 1),
		"no $LATEST":   strings.Replace(string(saved), `"qualifier":"$LATEST"`, `"qualifier":"9"`, 1),
		"bad version":  strings.Replace(string(saved), `"qualifier":"1"`, `"qualifier":"x"`, 1),
		"no blob":      strings.Replace(string(saved), `"blob":"`, `"blob":"","x":"`, 1),
		"bad alias":    strings.Replace(string(saved), `"name":"live"`, `"name":"7"`, 1),
		"empty region": strings.Replace(string(saved), `"region":"us-east-1"`, `"region":""`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			p, c := newProvider(t, time.Hour)
			c.create("before", zipOf(t, "x"), nil)

			require.Error(t, p.Restore(strings.NewReader(broken)))

			listed := c.ok(http.StatusOK, http.MethodGet, functionsPath, nil)
			assert.Empty(t, listed["Functions"], "a refused snapshot leaves Lambda empty")
		})
	}
}

// engineAt is a persistence engine on dir that loads and saves Lambda alone,
// and the provider it loaded, served, with the engine's assets as its
// package store.
func engineAt(t *testing.T, dir string) (*persist.Engine, *client) {
	t.Helper()

	eng := persist.New(persist.Config{
		PersistVarSet: true, BaseDir: dir, Frequency: time.Hour, Formats: []persist.Format{persist.FormatJSON},
		MountDetector: func(string) bool { return false },
	})
	t.Cleanup(func() { _ = eng.Close(t.Context()) })

	c := &client{t: t}
	p := lambda.New(func() lambda.Settings { return lambda.Settings{Host: c.host} }, func(string) {})
	lambda.SetTransitionDelay(p, time.Hour)
	t.Cleanup(func() { p.Close(t.Context()) })

	eng.Register(lambdaName, p.Registration().Persist)

	assets, err := eng.Assets(lambdaName)
	require.NoError(t, err)
	require.NoError(t, eng.Load(t.Context()))
	p.UseBlobs(persist.NewBlobStore(assets))

	c.p = p
	c.serve(eng)

	return eng, c
}

// assetFiles counts the package files under dir.
func assetFiles(t *testing.T, dir string) int {
	t.Helper()

	n := 0

	err := filepath.WalkDir(filepath.Join(dir, lambdaName, "assets"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Base(filepath.Dir(filepath.Dir(path))) == "blobs" {
			n++
		}

		return err
	})
	require.NoError(t, err)

	return n
}

// TestPersistedFunctionsSurviveARestart saves functions, versions, an alias
// and tags with their packages, and loads them in a new engine and provider.
func TestPersistedFunctionsSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	first, second := zipOf(t, "one"), zipOf(t, "two")

	eng, c := engineAt(t, dir)
	c.create("fn", first, obj{fieldTags: teamTags})
	c.active("fn")
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/versions", nil)
	c.ok(http.StatusOK, http.MethodPut, functionsPath+"/fn/code", obj{fieldZipFile: second})
	c.active("fn")
	c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/fn/aliases",
		obj{fieldName: aliasLive, fieldFunctionVersion: "1"})
	c.create("gone", first, nil)
	c.ok(http.StatusNoContent, http.MethodDelete, functionsPath+"/gone", nil)

	before := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/fn", nil)
	fnURL := c.ok(http.StatusCreated, http.MethodPost, "/2021-10-31/functions/fn/url?Qualifier=live",
		obj{fieldAuthType: authNone})

	require.NoError(t, eng.Flush(t.Context()))
	assert.Equal(t, 2, assetFiles(t, dir), "the two packages versions name, and not the deleted function's")
	require.NoError(t, eng.Close(t.Context()))

	oldHost := c.host
	_, c = engineAt(t, dir)

	after := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/fn", nil)
	assert.Equal(t, member(t, before, "Configuration")["RevisionId"], member(t, after, "Configuration")["RevisionId"])
	assert.Equal(t, teamTags, after[fieldTags])

	_, body := c.download(location(t, after))
	assert.Equal(t, second, body)

	byAlias := c.ok(http.StatusOK, http.MethodGet, functionsPath+"/fn?Qualifier=live", nil)
	_, body = c.download(location(t, byAlias))
	assert.Equal(t, first, body)

	gotURL := c.ok(http.StatusOK, http.MethodGet, "/2021-10-31/functions/fn/url?Qualifier=live", nil)
	madeURL, _ := fnURL["FunctionUrl"].(string)
	assert.Equal(t, strings.Replace(madeURL, oldHost, c.host, 1), gotURL["FunctionUrl"],
		"the URL is answered under the host the restarted gateway serves")
	assert.Equal(t, fnURL["CreationTime"], gotURL["CreationTime"])
}

// TestResetRemovesPackages: a reset of every account empties Lambda and
// removes its packages.
func TestResetRemovesPackages(t *testing.T) {
	blobs := newTrackedBlobs(t)
	p, c := newProvider(t, time.Hour)
	p.UseBlobs(blobs)

	c.create("a", zipOf(t, "a"), nil)
	c.create("b", zipOf(t, "b"), nil)
	require.Equal(t, 2, blobs.count())

	p.Reset("", "")

	assert.Equal(t, 0, blobs.count())
	assert.Empty(t, c.ok(http.StatusOK, http.MethodGet, functionsPath, nil)["Functions"])
}
