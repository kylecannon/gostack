package dynamodb_test

import (
	"bytes"
	"os"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/service/dynamodb"
	"github.com/stretchr/testify/require"
)

// The v1 fixtures are frozen: never edited. A change that fails these tests
// changes the format, so it raises snapshotVersion and adds fixtures of the new
// version.

// Test_Restore_loadsVersion1 restores testdata/snapshot-v1.json, DynamoDB's
// tables at snapshot version 1, and saves it back to the same bytes.
func Test_Restore_loadsVersion1(t *testing.T) {
	saved, err := os.ReadFile("testdata/snapshot-v1.json")
	require.NoError(t, err)

	s := newStack(t)
	require.Equal(t, 1, s.provider.SnapshotVersion())
	require.NoError(t, s.provider.Restore(bytes.NewReader(saved)))
	require.Equal(t, string(saved), string(snapshotOf(t, s.provider)))
}

// Test_RestoreStreams_loadsVersion1 restores testdata/snapshot-v1-streams.*,
// the tables and then dynamodbstreams' records at snapshot version 1, and saves
// the records back to the same bytes.
func Test_RestoreStreams_loadsVersion1(t *testing.T) {
	tables, err := os.ReadFile("testdata/snapshot-v1-streams.tables.json")
	require.NoError(t, err)

	streams, err := os.ReadFile("testdata/snapshot-v1-streams.streams.json")
	require.NoError(t, err)

	// The records were written at 2026-11-23T09:54Z; a record past the 24-hour
	// retention reads as trimmed, so the clock stays a minute past them.
	written := time.Date(2026, time.November, 23, 9, 55, 0, 0, time.UTC)

	s := newStack(t)
	dynamodb.SetClock(s.provider, func() time.Time { return written })
	require.NoError(t, s.provider.Restore(bytes.NewReader(tables)))
	require.NoError(t, s.provider.RestoreStreams(bytes.NewReader(streams)))
	require.Len(t, s.records(t, "orders"), 5, "every record the file held for orders is back")

	// The streams snapshot holds the records of the tables' latest cut.
	savedOf(t, s.provider)

	var again bytes.Buffer
	require.NoError(t, s.provider.SnapshotStreams(&again))
	require.Equal(t, string(streams), again.String())
}
