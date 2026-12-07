package lambda_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/require"
)

// The count ladders of the snapshot and restore cells: functions, each with
// $LATEST, one published version and an alias. A restore of 1,000 took 7.7
// to 8.0 ms on an M-series Mac, at the 8 ms limit, so a restore stops at
// 500; a snapshot of 1,000 took 4.2 to 4.4 ms.
//
// The state=full cells give each function, besides, a layer of its own with
// a permission, which the function names; a resource policy on its version;
// a URL on its alias; a code signing config; and, on every other function, a
// provisioned concurrency config on its alias (the account's 900 would
// refuse one on each of 1,000). A restore of them recounts each State's
// allocation and indexes the URLs again. On an M1 Max a snapshot of 1,000
// took 9.1 to 9.4 ms, so a snapshot stops at 500, and a restore of 500 took
// 7.9 to 8.0 ms, at the limit, so a restore stops at 250.
var (
	snapshotSizes     = []int{10, 1000}
	restoreSizes      = []int{10, 500}
	snapshotFullSizes = []int{10, 500}
	restoreFullSizes  = []int{10, 250}
)

// snapshotOf is a provider holding count functions, and its snapshot; with
// full, each function also holds the state the state=full cells name.
//
//nolint:revive // flag-parameter: full is the state axis of the matrix.
func snapshotOf(b *testing.B, count int, full bool) (*benchLambda, []byte) {
	b.Helper()

	l := newBenchLambda(b, false)
	lambda.SetConnect(l.p, func(context.Context) (lambda.Engine, error) {
		return nil, errors.New("no container engine in a benchmark")
	})

	code := benchZip(b, 1<<10)

	for i := range count {
		create := zipBody(workerName(i), code)

		if full {
			layer := workerName(i)
			l.must(b, http.MethodPost, layersPath+"/"+layer+"/versions", layerPublish(code), http.StatusCreated)
			l.must(b, http.MethodPost, layersPath+"/"+layer+"/versions/1/policy", layerGrant("keep"),
				http.StatusCreated)

			create[fieldLayers] = []string{layerPrefix + layer + ":1"}
		}

		l.must(b, http.MethodPost, functionsPath, create, http.StatusCreated)
	}

	lambda.SettleAll(l.p)

	for i := range count {
		fn := workerName(i)
		l.must(b, http.MethodPost, functionsPath+"/"+fn+"/versions", nil, http.StatusCreated)
		l.must(b, http.MethodPost, functionsPath+"/"+fn+"/aliases",
			obj{fieldName: aliasLive, fieldFunctionVersion: "1"}, http.StatusCreated)

		if full {
			fullState(b, l, fn, i%2 == 0)
		}
	}

	lambda.WaitWork(l.p)

	var buf bytes.Buffer
	require.NoError(b, l.p.Snapshot(&buf))

	return l, buf.Bytes()
}

// fullState gives the function fn, which has version 1 and the alias live,
// a policy on the version, a URL on the alias, a code signing config and,
// with provisioned, a provisioned concurrency config on the alias.
//
//nolint:revive // flag-parameter: provisioned picks the functions that get a config.
func fullState(b *testing.B, l *benchLambda, fn string, provisioned bool) {
	b.Helper()

	l.must(b, http.MethodPost, functionsPath+"/"+fn+"/policy?Qualifier=1", permission("keep", "s3.amazonaws.com"),
		http.StatusCreated)
	l.must(b, http.MethodPost, urlPath+fn+"/url?Qualifier="+aliasLive, obj{fieldAuthType: authNone},
		http.StatusCreated)

	answer, err := l.answer(http.MethodPost, cscPath, []byte(benchPublishers), http.StatusCreated)
	require.NoError(b, err)

	var made struct {
		Config cscARN `json:"CodeSigningConfig"`
	}

	require.NoError(b, json.Unmarshal(answer, &made))
	l.must(b, http.MethodPut, cscFunctionPath+fn+"/code-signing-config", made.Config, http.StatusOK)

	if provisioned {
		l.must(b, http.MethodPut, provisionedPathOf(fn, aliasLive), obj{fieldProvisions: 1}, http.StatusAccepted)
	}
}

// stateCell is the name of a snapshot or restore cell.
//
//nolint:revive // flag-parameter: full is the state axis of the matrix.
func stateCell(count int, full bool) string {
	if full {
		return fmt.Sprintf("functions=%d/state=full", count)
	}

	return fmt.Sprintf("functions=%d", count)
}

// BenchmarkSnapshot writes the snapshot of each size.
func BenchmarkSnapshot(b *testing.B) {
	for _, full := range []bool{false, true} {
		sizes := map[bool][]int{false: snapshotSizes, true: snapshotFullSizes}[full]

		for _, count := range sizes {
			b.Run(stateCell(count, full), func(b *testing.B) {
				l, saved := snapshotOf(b, count, full)

				b.SetBytes(int64(len(saved)))
				b.ReportAllocs()

				for b.Loop() {
					require.NoError(b, l.p.Snapshot(io.Discard))
				}
			})
		}
	}
}

// BenchmarkRestore reads the snapshot of each size back over the same
// functions, so no package is removed.
func BenchmarkRestore(b *testing.B) {
	for _, full := range []bool{false, true} {
		sizes := map[bool][]int{false: restoreSizes, true: restoreFullSizes}[full]

		for _, count := range sizes {
			b.Run(stateCell(count, full), func(b *testing.B) {
				l, saved := snapshotOf(b, count, full)

				b.SetBytes(int64(len(saved)))
				b.ReportAllocs()

				for b.Loop() {
					require.NoError(b, l.p.Restore(bytes.NewReader(saved)))
				}
			})
		}
	}
}
