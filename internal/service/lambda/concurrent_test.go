package lambda_test

import (
	"bytes"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConcurrentCallsSnapshotAndReset runs updates, publishes, aliases, tags,
// deletes, snapshots, restores and resets against the same functions at once,
// while transitions fire. Under -race it fails on a data race; at the end
// every live package is named by a version, and Close stops the transitions
// still armed.
func TestConcurrentCallsSnapshotAndReset(t *testing.T) {
	blobs := newTrackedBlobs(t)
	p, c := newProvider(t, time.Millisecond)
	p.UseBlobs(blobs)

	const workers, rounds = 4, 15

	var wg sync.WaitGroup

	for w := range workers {
		wg.Go(func() {
			name := "fn" + strconv.Itoa(w%2)

			for i := range rounds {
				code := zipOf(t, name+strconv.Itoa(i))
				c.call(http.MethodPost, functionsPath, zipBody(name, code))
				c.call(http.MethodPut, functionsPath+"/"+name+"/code", obj{fieldZipFile: code, fieldPublish: true})
				c.call(http.MethodPut, functionsPath+"/"+name+"/configuration", obj{fieldTimeout: i + 1})
				c.call(http.MethodPost, functionsPath+"/"+name+"/versions", nil)
				c.call(http.MethodPost, functionsPath+"/"+name+"/aliases", obj{fieldName: "a", fieldFunctionVersion: "1"})
				c.call(http.MethodPost, "/2017-03-31/tags/"+arnPrefix+name, obj{fieldTags: obj{"k": strconv.Itoa(i)}})
				c.call(http.MethodGet, functionsPath+"/"+name, nil)
				c.call(http.MethodGet, functionsPath+"?FunctionVersion=ALL", nil)

				if i%5 == 4 {
					c.call(http.MethodDelete, functionsPath+"/"+name, nil)
				}
			}
		})
	}

	wg.Go(func() {
		for range rounds {
			var buf bytes.Buffer
			if !assert.NoError(t, p.Snapshot(&buf)) {
				return
			}

			assert.NoError(t, p.Restore(&buf))
		}
	})

	wg.Go(func() {
		for range 3 {
			time.Sleep(2 * time.Millisecond)
			p.Reset("000000000000", "us-east-1")
		}
	})

	wg.Wait()

	named := map[string]bool{}

	var buf bytes.Buffer
	require.NoError(t, p.Snapshot(&buf))

	for id := range p.References() {
		named[id] = true
	}

	for _, id := range blobs.ids() {
		assert.True(t, named[id], "blob %s is live but no version names it", id)
	}

	for id := range named {
		assert.Contains(t, blobs.ids(), id, "a version names blob %s, which is gone", id)
	}

	p.Close(t.Context())
}
