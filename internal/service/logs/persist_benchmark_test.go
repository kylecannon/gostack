package logs_test

import (
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/stretchr/testify/require"
)

// The persistence rows of the Logs matrix (docs/standards.md, "Benchmarks",
// axis "Persistence"): the snapshot and restore of a region holding 10 or
// 1,000 groups, each with one stream of one event of 128 bytes. In a 4 CPU
// container the 1,000-group snapshot took 1.8 to 2.0 ms and the restore 2.9 to
// 3.1 ms; with 10 events a group, the restore took 7.1 to 8.0 ms on a 10-core
// Mac, too close to the 8 ms a cell may take.

// snapshotSizes are the groups a snapshot and a restore run at.
var snapshotSizes = []int{10, 1_000}

// filled is a provider holding count groups, each with one stream of one
// event.
func filled(b *testing.B, count int) *logs.Provider {
	b.Helper()

	p := logs.New()
	h := handlerFor(b, p, nil)
	events := []obj{{kTimestamp: time.Now().UnixMilli(), kMessage: strings.Repeat("x", 128)}}

	for i := range count {
		group := "/aws/lambda/bench-" + strconv.Itoa(i)
		mustSend(b, h, "CreateLogGroup", obj{kLogGroupName: group})
		mustSend(b, h, "CreateLogStream", obj{kLogGroupName: group, kLogStreamName: nameShared})
		mustSend(b, h, "PutLogEvents", obj{kLogGroupName: group, kLogStreamName: nameShared, kLogEvents: events})
	}

	return p
}

func BenchmarkSnapshot(b *testing.B) {
	for _, count := range snapshotSizes {
		b.Run(fmt.Sprintf("groups=%d", count), func(b *testing.B) {
			p := filled(b, count)

			var size bytes.Buffer
			require.NoError(b, p.Snapshot(&size))
			b.SetBytes(int64(size.Len()))
			b.ReportAllocs()

			for b.Loop() {
				require.NoError(b, p.Snapshot(io.Discard))
			}
		})
	}
}

func BenchmarkRestore(b *testing.B) {
	for _, count := range snapshotSizes {
		b.Run(fmt.Sprintf("groups=%d", count), func(b *testing.B) {
			var saved bytes.Buffer
			require.NoError(b, filled(b, count).Snapshot(&saved))

			p := logs.New()

			b.SetBytes(int64(saved.Len()))
			b.ReportAllocs()

			for b.Loop() {
				require.NoError(b, p.Restore(bytes.NewReader(saved.Bytes())))
			}
		})
	}
}
