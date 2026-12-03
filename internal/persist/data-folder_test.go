package persist_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/persist"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// versioned is a fake that reads snapshot versions up to 1.
type versioned struct {
	fake
}

func (*versioned) SnapshotVersion() int { return 1 }

var _ persist.Versioned = (*versioned)(nil)

// Test_Engine_Load_LeavesANewerFileUntouched loads a state file a newer gostack
// wrote, whose body this build could not decode. It stays byte for byte where
// it is, as does the other format's file behind it, the service starts empty,
// is neither saved nor reported as persisted, and the log names the file and
// both versions.
func Test_Engine_Load_LeavesANewerFileUntouched(t *testing.T) {
	newer := `{"v":2,"data":{"changed":[1,2,3]}}`
	bin := "state:older"

	base := t.TempDir()
	dir := filepath.Join(base, sqs)
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, jsonFile), []byte(newer), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, binFile), []byte(bin), 0o600))

	temp := filepath.Join(dir, jsonFile+".tmp-newer")
	require.NoError(t, os.WriteFile(temp, []byte("the newer gostack's save"), 0o600))

	var logs syncBuffer

	e := persist.New(loggedCfg(base, &logs))
	s := &versioned{}
	e.Register(sqs, s)

	err := e.Load(t.Context())
	require.ErrorIs(t, err, persist.ErrUnsafe)
	assert.Contains(t, err.Error(), "newer gostack")

	assert.Empty(t, s.get(), "Restore never saw the file")
	assert.False(t, e.Enabled(sqs))
	assert.False(t, e.Saving(sqs), "health reports persisted false")
	assert.Empty(t, quarantined(t, dir, jsonFile), "nothing is moved aside")
	assert.Contains(t, logs.String(), filepath.Join(dir, jsonFile))
	assert.Contains(t, logs.String(), "version=2")
	assert.Contains(t, logs.String(), "reads=1")

	s.set(stateB)
	e.MarkDirty(sqs)
	require.ErrorIs(t, e.Flush(t.Context()), persist.ErrUnsafe)
	require.ErrorIs(t, e.Close(t.Context()), persist.ErrUnsafe)

	assert.Equal(t, newer, readFile(t, filepath.Join(dir, jsonFile)), "the newer file is byte-identical")
	assert.Equal(t, bin, readFile(t, filepath.Join(dir, binFile)), "no later format is tried or replaced")
	assert.FileExists(t, temp, "no temp file beside it is removed")
}

// Test_Engine_Load_VersionCheck covers the heads the version check reads: a
// version the service reads loads, and a version the service does not declare,
// or a head that is not {"v":N, goes to Restore as before.
func Test_Engine_Load_VersionCheck(t *testing.T) {
	tests := []struct {
		name       string
		give       string
		giveSnap   persist.Snapshotter
		wantUnsafe bool
		wantMoved  bool
	}{
		{name: "the version it reads", give: `{"v":1}`, giveSnap: &versioned{}, wantMoved: true},
		{name: "a newer version, spaced", give: " {\n \"v\" : 7 }", giveSnap: &versioned{}, wantUnsafe: true},
		{name: "a newer version, the service not versioned", give: `{"v":2}`, giveSnap: &fake{}, wantMoved: true},
		{name: "a newer version not first", give: `{"data":{"v":1},"v":2}`, giveSnap: &versioned{}, wantUnsafe: true},
		{
			name: "a newer version after invalid UTF-8", give: "{\"data\":\"\xff\",\"v\":2}",
			giveSnap: &versioned{}, wantUnsafe: true,
		},
		{
			name: "a newer version after a repeated name", give: `{"a":1,"a":2,"v":2}`,
			giveSnap: &versioned{}, wantUnsafe: true,
		},
		{name: "a newer version after a BOM", give: "\xef\xbb\xbf" + `{"v":2}`, giveSnap: &versioned{}, wantUnsafe: true},
		{
			name: "a newer version past the head", give: strings.Repeat(" ", 300) + `{"v":2}`,
			giveSnap: &versioned{}, wantUnsafe: true,
		},
		{name: "a ten digit version", give: `{"v":1234567890}`, giveSnap: &versioned{}, wantUnsafe: true},
		{
			name: "a version past int64", give: `{"v":123456789012345678901234567890}`,
			giveSnap: &versioned{}, wantUnsafe: true,
		},
		{name: "an older version", give: `{"v":0,"data":{}}`, giveSnap: &versioned{}, wantMoved: true},
		{name: "no version", give: `{"data":{}}`, giveSnap: &versioned{}, wantMoved: true},
		{name: "a version that is no integer", give: `{"v":2.5}`, giveSnap: &versioned{}, wantMoved: true},
		{name: "a negative version", give: `{"x":1,"v":-2}`, giveSnap: &versioned{}, wantMoved: true},
		{name: "not an object", give: `[2]`, giveSnap: &versioned{}, wantMoved: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, sqs)
			require.NoError(t, os.MkdirAll(dir, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(dir, jsonFile), []byte(tt.give), 0o600))

			e := persist.New(baseCfg(base))
			e.Register(sqs, tt.giveSnap)

			err := e.Load(t.Context())
			if tt.wantUnsafe {
				require.ErrorIs(t, err, persist.ErrUnsafe)
				assert.Equal(t, tt.give, readFile(t, filepath.Join(dir, jsonFile)))
			} else {
				require.NoError(t, err)
			}

			assert.Equal(t, tt.wantMoved, len(quarantined(t, dir, jsonFile)) == 1)
		})
	}
}

// Test_Engine_Load_MovesLocalstackPersistDataAside loads the store.json
// localstack-persist writes: jsonpickle's flattened state in the same
// {"v":1,"data":...} envelope as gostack's. Restore never sees it; it is moved
// aside, and the log says what it looks like.
func Test_Engine_Load_MovesLocalstackPersistDataAside(t *testing.T) {
	lp := `{"v":1,"data":{"py/object":"localstack.services.stores.AccountRegionBundle",` +
		`"py/state":{"service_name":"sqs"}}}`

	base := t.TempDir()
	dir := filepath.Join(base, sqs)
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, jsonFile), []byte(lp), 0o600))

	var logs syncBuffer

	e := persist.New(loggedCfg(base, &logs))
	s := &versioned{}
	e.Register(sqs, s)

	require.NoError(t, e.Load(t.Context()))

	moved := quarantined(t, dir, jsonFile)
	require.Len(t, moved, 1)
	assert.Equal(t, lp, readFile(t, moved[0]))
	assert.Contains(t, logs.String(), "looks like localstack-persist data, which gostack cannot read")
	assert.True(t, e.Saving(sqs), "the service saves once the file is out of the way")
}

// follower is a fake that follows sqs.
type follower struct {
	fake
}

func (*follower) Follows() string { return sqs }

// Test_Engine_Saving_FollowerOfARefusedLeader refuses the leader's newer state
// file and loads its follower's: the follower is saved only right after its
// leader, which is never saved now, so it is not reported as saving either.
func Test_Engine_Saving_FollowerOfARefusedLeader(t *testing.T) {
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(base, sqs), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(base, sqs, jsonFile), []byte(`{"v":2}`), 0o600))

	e := persist.New(baseCfg(base))
	e.Register(sqs, &versioned{})
	e.Register(sts, &follower{})

	require.ErrorIs(t, e.Load(t.Context()), persist.ErrUnsafe)
	assert.False(t, e.Saving(sqs))
	assert.True(t, e.Enabled(sts), "the follower itself is not refused")
	assert.False(t, e.Saving(sts), "nor is it saved")

	alone := persist.New(persist.Config{BaseDir: base, PersistVarSet: true, Services: map[string]bool{sqs: false}})
	alone.Register(sts, &follower{})
	assert.False(t, alone.Saving(sts), "a follower whose leader is not persisted is never saved")
}

// Test_Engine_Saving_FalseWhileSavesFail makes the service's state dir
// unwritable: the first flush that fails turns Saving false, and the first that
// succeeds turns it true again.
func Test_Engine_Saving_FalseWhileSavesFail(t *testing.T) {
	skipIfRoot(t)

	base := t.TempDir()
	dir := filepath.Join(base, sqs)

	e := persist.New(baseCfg(base))
	s := &fake{}
	e.Register(sqs, s)
	t.Cleanup(func() { _ = e.Close(t.Context()) })

	s.set(stateA)
	e.MarkDirty(sqs)
	require.NoError(t, e.Flush(t.Context()))
	assert.True(t, e.Saving(sqs))

	require.NoError(t, os.Chmod(dir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	s.set(stateB)
	e.MarkDirty(sqs)

	err := e.Flush(t.Context())
	require.Error(t, err)
	require.NotErrorIs(t, err, persist.ErrUnsafe, "a failing save is retried, not refused")
	assert.False(t, e.Saving(sqs), "one failed flush is enough")
	assert.True(t, e.Enabled(sqs), "the service is still persisted, and keeps its assets")

	require.NoError(t, os.Chmod(dir, 0o700))
	require.NoError(t, e.Flush(t.Context()))
	assert.True(t, e.Saving(sqs), "the next save that succeeds ends it")
	assert.Equal(t, stateB, readFile(t, filepath.Join(dir, jsonFile)))
}
