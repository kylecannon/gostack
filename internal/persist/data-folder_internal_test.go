package persist

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeMountinfo writes a mountinfo file that lists the mount points, each on
// ext4, and returns its path.
func writeMountinfo(t *testing.T, points ...string) string {
	t.Helper()

	var b strings.Builder

	for i, p := range points {
		fmt.Fprintf(&b, "%d 1 8:1 / %s rw - %s /dev/sda1 rw\n", 30+i, p, fsExt4)
	}

	path := filepath.Join(t.TempDir(), "mountinfo")
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o600))

	return path
}

// Test_Config_baseDir_MountUnderPersistedData turns persistence on for a
// mount at /persisted-data or under it, with no PERSIST_* variable, and for
// nothing else.
func Test_Config_baseDir_MountUnderPersistedData(t *testing.T) {
	tests := []struct {
		name   string
		points []string
		want   string
	}{
		{name: "a volume for one service", points: []string{"/", "/persisted-data/s3"}, want: DefaultBaseDir},
		{name: "a volume at the base dir", points: []string{"/persisted-data"}, want: DefaultBaseDir},
		{name: "a sibling with the same prefix", points: []string{"/persisted-data-old"}},
		{name: "nothing mounted there", points: []string{"/", "/data"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{mountinfo: writeMountinfo(t, tt.points...)}
			assert.Equal(t, tt.want, cfg.baseDir())
		})
	}

	cfg := Config{Persistence: true, mountinfo: writeMountinfo(t, "/data")}
	assert.Equal(t, StateDir, cfg.baseDir(), "PERSISTENCE=1 alone keeps its dir")
}

// Test_Engine_warnMoved logs both dirs when PERSISTENCE=1 is set, a PERSIST_*
// variable moved the base dir, and the PERSISTENCE=1 dir holds state; and says
// nothing when that dir holds none or is the base dir.
func Test_Engine_warnMoved(t *testing.T) {
	tests := []struct {
		name        string
		persistence bool
		state       bool
		same        bool
		want        bool
	}{
		{name: "moved, with state left behind", persistence: true, state: true, want: true},
		{name: "moved, nothing left behind", persistence: true},
		{name: "PERSISTENCE unset", state: true},
		{name: "not moved", persistence: true, state: true, same: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateDir, base := t.TempDir(), t.TempDir()
			if tt.same {
				base = stateDir
			}

			if tt.state {
				require.NoError(t, os.MkdirAll(filepath.Join(stateDir, "sqs"), 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(stateDir, "sqs", "store.json"), []byte("{}"), 0o600))
			}

			var logs strings.Builder

			e := New(Config{
				Persistence: true, PersistVarSet: true, BaseDir: base, Frequency: Immediate,
				MountDetector: func(string) bool { return false },
				Logger:        slog.New(slog.NewTextHandler(&logs, nil)), stateDir: stateDir,
			})
			e.cfg.Persistence = tt.persistence
			e.Register("sqs", nopSnapshotter{})
			e.Register("sns", nopSnapshotter{})

			// The startup Load gives the warning; the second Load does not.
			_ = e.Load(t.Context())
			_ = e.Load(t.Context())

			if !tt.want {
				assert.NotContains(t, logs.String(), "PERSISTENCE=1 state is in the other dir")

				return
			}

			assert.Equal(t, 1, strings.Count(logs.String(), "PERSISTENCE=1 state is in the other dir"), logs.String())
			assert.Contains(t, logs.String(), "dir="+base)
			assert.Contains(t, logs.String(), "other_dir="+stateDir)
			assert.Contains(t, logs.String(), "services=sqs\n", "only the service with state left behind")
		})
	}
}
