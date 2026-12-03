package persist_test

import (
	"os"
	"path/filepath"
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
		{name: "no version first", give: `{"data":1,"v":2}`, giveSnap: &versioned{}, wantMoved: true},
		{name: "an older version", give: `{"v":0,"data":{}}`, giveSnap: &versioned{}, wantMoved: true},
		{name: "a version too long to be one", give: `{"v":12345678901}`, giveSnap: &versioned{}, wantMoved: true},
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

// Test_Engine_Lock refuses a second lock on a base dir, from another open file
// as another process would hold it, until the first is released.
func Test_Engine_Lock(t *testing.T) {
	base := filepath.Join(t.TempDir(), "not", "made")

	first := persist.New(baseCfg(base))
	require.NoError(t, first.Lock(), "the lock makes the base dir")
	assert.FileExists(t, filepath.Join(base, ".gostack.lock"))

	second := persist.New(baseCfg(base))
	err := second.Lock()
	require.ErrorIs(t, err, persist.ErrLocked)
	assert.Contains(t, err.Error(), base)

	first.Unlock()
	require.NoError(t, second.Lock(), "free once the first lets go")
	second.Unlock()
	second.Unlock()

	off := persist.New(persist.Config{MountDetector: func(string) bool { return false }})
	require.NoError(t, off.Lock(), "persistence off takes no lock")
	off.Unlock()
}

// Test_Engine_Lock_ReadOnlyBaseDir starts on a base dir that cannot be written:
// with a lock file left in it the lock is still taken, read only, and with none
// gostack starts unlocked, as it did before the lock.
func Test_Engine_Lock_ReadOnlyBaseDir(t *testing.T) {
	skipIfRoot(t)

	withFile, without := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(withFile, ".gostack.lock"), nil, 0o600))

	for _, dir := range []string{withFile, without} {
		require.NoError(t, os.Chmod(dir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}

	held := persist.New(baseCfg(withFile))
	require.NoError(t, held.Lock())
	t.Cleanup(held.Unlock)
	require.ErrorIs(t, persist.New(baseCfg(withFile)).Lock(), persist.ErrLocked)

	var logs syncBuffer

	unlocked := persist.New(loggedCfg(without, &logs))
	require.NoError(t, unlocked.Lock())
	assert.Contains(t, logs.String(), "lock could not be taken")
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
