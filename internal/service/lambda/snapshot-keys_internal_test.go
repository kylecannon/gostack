package lambda

import (
	"testing"

	"github.com/kylecannon/gostack/internal/persist/persisttest"
)

// Test_snapshotV1_holdsEveryKey fails when testdata/snapshot-v1-extras.json
// holds no member for a field of the snapshot types. That file is the frozen
// snapshot-v1.json plus the members added since, the event source mappings,
// so every field is covered and a renamed one fails a restore test.
func Test_snapshotV1_holdsEveryKey(t *testing.T) {
	persisttest.RequireEveryKey[snapshotFile](t, "testdata/snapshot-v1-extras.json")
}
