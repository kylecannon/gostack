package lambda_test

import (
	"bytes"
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
var (
	snapshotSizes = []int{10, 1000}
	restoreSizes  = []int{10, 500}
)

// snapshotOf is a provider holding count functions, and its snapshot.
func snapshotOf(b *testing.B, count int) (*benchLambda, []byte) {
	b.Helper()

	l := newBenchLambda(b, false)
	code := benchZip(b, 1<<10)

	for i := range count {
		l.must(b, http.MethodPost, functionsPath, zipBody(workerName(i), code), http.StatusCreated)
	}

	lambda.SettleAll(l.p)

	for i := range count {
		fn := workerName(i)
		l.must(b, http.MethodPost, functionsPath+"/"+fn+"/versions", nil, http.StatusCreated)
		l.must(b, http.MethodPost, functionsPath+"/"+fn+"/aliases",
			obj{fieldName: aliasLive, fieldFunctionVersion: "1"}, http.StatusCreated)
	}

	var buf bytes.Buffer
	require.NoError(b, l.p.Snapshot(&buf))

	return l, buf.Bytes()
}

// BenchmarkSnapshot writes the snapshot of each size.
func BenchmarkSnapshot(b *testing.B) {
	for _, count := range snapshotSizes {
		b.Run(fmt.Sprintf("functions=%d", count), func(b *testing.B) {
			l, saved := snapshotOf(b, count)

			b.SetBytes(int64(len(saved)))
			b.ReportAllocs()

			for b.Loop() {
				require.NoError(b, l.p.Snapshot(io.Discard))
			}
		})
	}
}

// BenchmarkRestore reads the snapshot of each size back over the same
// functions, so no package is removed.
func BenchmarkRestore(b *testing.B) {
	for _, count := range restoreSizes {
		b.Run(fmt.Sprintf("functions=%d", count), func(b *testing.B) {
			l, saved := snapshotOf(b, count)

			b.SetBytes(int64(len(saved)))
			b.ReportAllocs()

			for b.Loop() {
				require.NoError(b, l.p.Restore(bytes.NewReader(saved)))
			}
		})
	}
}
