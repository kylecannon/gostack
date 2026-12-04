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

// lockFile is the name of the file Lock takes in each dir.
const lockFile = ".gostack.lock"

// skipWithoutLock skips a test of the lock where the platform has no flock, and
// Lock takes none.
func skipWithoutLock(t *testing.T) {
	t.Helper()

	if !persist.LockSupported {
		t.Skip("no flock on this platform; Lock takes no lock")
	}
}

// Test_Engine_Lock refuses a second lock on a base dir, from another open file
// as another process would hold it, until the first is released.
func Test_Engine_Lock(t *testing.T) {
	skipWithoutLock(t)

	base := filepath.Join(t.TempDir(), "not", "made")

	first := persist.New(baseCfg(base))
	first.Register(sqs, &fake{})
	require.NoError(t, first.Lock(), "the lock makes the base dir")
	assert.FileExists(t, filepath.Join(base, lockFile))
	assert.FileExists(t, filepath.Join(base, sqs, lockFile), "and the service's dir")

	second := persist.New(baseCfg(base))
	err := second.Lock()
	require.ErrorIs(t, err, persist.ErrLocked)
	assert.Contains(t, err.Error(), filepath.Join(base, lockFile))

	first.Unlock()
	require.NoError(t, second.Lock(), "free once the first lets go")
	second.Unlock()
	second.Unlock()

	off := persist.New(persist.Config{MountDetector: func(string) bool { return false }})
	require.NoError(t, off.Lock(), "persistence off takes no lock")
	off.Unlock()
}

// Test_Engine_Lock_SharedServiceDir is two containers with base dirs of their
// own and one volume at the same service's dir, as -v vol:/persisted-data/sqs
// gives each: the process that holds the service dir's lock refuses the other,
// whose base dir lock is free. Here the holder is an engine whose base dir is
// that service dir, so both take the same file. The refused engine lets go of
// the base dir lock it took.
func Test_Engine_Lock_SharedServiceDir(t *testing.T) {
	skipWithoutLock(t)

	base := t.TempDir()
	shared := filepath.Join(base, sqs)

	holder := persist.New(baseCfg(shared))
	require.NoError(t, holder.Lock())

	e := persist.New(baseCfg(base))
	e.Register(sts, &fake{})
	e.Register(sqs, &fake{})

	err := e.Lock()
	require.ErrorIs(t, err, persist.ErrLocked)
	assert.Contains(t, err.Error(), filepath.Join(shared, lockFile))

	other := persist.New(baseCfg(base))
	other.Register(sts, &fake{})
	require.NoError(t, other.Lock(), "the refused engine holds no lock")
	other.Unlock()

	holder.Unlock()
	require.NoError(t, e.Lock(), "free once the holder lets go")
	e.Unlock()
}

// Test_Engine_Lock_Unwritable starts on dirs that cannot be written: with a lock
// file left in one the lock is still taken, read only, and with none gostack
// starts unlocked, with a warning, since it can neither sweep nor save there.
func Test_Engine_Lock_Unwritable(t *testing.T) {
	skipWithoutLock(t)
	skipIfRoot(t)

	withFile, without := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(withFile, lockFile), nil, 0o600))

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
	unlocked.Register(sqs, &fake{})
	require.NoError(t, unlocked.Lock())
	assert.Contains(t, logs.String(), "no lock can be taken on the dir")
	assert.True(t, unlocked.Enabled(sqs), "a dir it cannot write to is no reason to turn the service off")

	// A base dir it cannot make has no service dir to lock either.
	var missingLogs syncBuffer

	missing := persist.New(loggedCfg(filepath.Join(without, "missing"), &missingLogs))
	missing.Register(sqs, &fake{})
	require.NoError(t, missing.Lock())
	assert.Equal(t, 2, strings.Count(missingLogs.String(), "no lock can be taken on the dir"),
		"the base dir and the service's are each warned of")
	assert.True(t, missing.Enabled(sqs), "a base dir it cannot make is no reason to turn the service off")
}

// Test_Engine_Lock_Unsafe turns a service off whose dir's lock cannot be taken
// for any reason but a dir it cannot write to: a lock file it cannot open,
// which another user's gostack may hold, or a service dir that is a link out of
// the base dir, where nothing is made. A base dir's lock file it cannot open
// turns every service off. Lock itself succeeds: gostack starts, and health
// says what is not persisted.
func Test_Engine_Lock_Unsafe(t *testing.T) {
	skipWithoutLock(t)

	t.Run("a lock file it cannot open", func(t *testing.T) {
		skipIfRoot(t)

		base := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(base, sqs), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(base, sqs, lockFile), nil, 0o000))

		var logs syncBuffer

		e := persist.New(loggedCfg(base, &logs))
		e.Register(sqs, &fake{})
		e.Register(sts, &fake{})
		require.NoError(t, e.Lock())
		t.Cleanup(e.Unlock)

		assert.False(t, e.Enabled(sqs))
		assert.True(t, e.Enabled(sts))
		assert.Contains(t, logs.String(), filepath.Join(base, sqs, lockFile))
	})

	t.Run("a service dir that leaves the base dir", func(t *testing.T) {
		base, outside := t.TempDir(), t.TempDir()
		require.NoError(t, os.Symlink(outside, filepath.Join(base, sqs)))

		e := persist.New(baseCfg(base))
		e.Register(sqs, &fake{})
		require.NoError(t, e.Lock())
		t.Cleanup(e.Unlock)

		assert.False(t, e.Enabled(sqs))
		assert.NoFileExists(t, filepath.Join(outside, lockFile), "nothing is made outside the base dir")
	})

	t.Run("a base dir lock file it cannot open", func(t *testing.T) {
		skipIfRoot(t)

		base := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(base, lockFile), nil, 0o000))

		e := persist.New(baseCfg(base))
		e.Register(sqs, &fake{})
		e.Register(sts, &fake{})
		require.NoError(t, e.Lock())
		t.Cleanup(e.Unlock)

		assert.False(t, e.Enabled(sqs))
		assert.False(t, e.Enabled(sts))
		assert.NoDirExists(t, filepath.Join(base, sqs), "no service dir is locked, nor made")
	})
}
