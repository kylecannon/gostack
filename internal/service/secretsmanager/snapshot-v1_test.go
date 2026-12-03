package secretsmanager_test

import (
	"bytes"
	"os"
	"testing"

	"github.com/kylecannon/gostack/internal/service/secretsmanager"
	"github.com/stretchr/testify/require"
)

// Test_Restore_loadsVersion1 restores testdata/snapshot-v1.json, the frozen
// fixture of snapshot version 1, and saves it back to the same bytes. The file
// is never edited: a change that fails this test changes the format, so it
// raises snapshotVersion and adds a fixture of the new version.
func Test_Restore_loadsVersion1(t *testing.T) {
	saved, err := os.ReadFile("testdata/snapshot-v1.json")
	require.NoError(t, err)

	p := secretsmanager.New(nil)
	require.Equal(t, 1, p.SnapshotVersion())
	require.NoError(t, p.Restore(bytes.NewReader(saved)))

	var again bytes.Buffer
	require.NoError(t, p.Snapshot(&again))
	require.Equal(t, string(saved), again.String())
}
