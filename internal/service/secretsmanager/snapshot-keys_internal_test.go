package secretsmanager

import (
	"testing"

	"github.com/kylecannon/gostack/internal/persist/persisttest"
)

// Test_snapshotV1_holdsEveryKey fails when testdata/snapshot-v1.json holds no
// member for a field of the snapshot types, so the frozen fixture covers every
// field and a renamed one fails Test_Restore_loadsVersion1.
func Test_snapshotV1_holdsEveryKey(t *testing.T) {
	persisttest.RequireEveryKey[snapshotFile](t, "testdata/snapshot-v1.json")
}
