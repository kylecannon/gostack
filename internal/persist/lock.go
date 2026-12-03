package persist

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// lockName is the file in the base dir that the process using it holds an
// exclusive lock on.
const lockName = ".gostack.lock"

// ErrLocked is wrapped by the error [Engine.Lock] returns when another process
// holds the base dir.
var ErrLocked = errors.New("another gostack process is using the base dir")

// Lock takes the base dir for this process: an exclusive lock on
// <base>/.gostack.lock, which it makes, and the base dir with it, when they are
// missing. The lock is held until Unlock or the end of the process, which the
// kernel ends it at however the process ends. Lock comes before anything reads
// or writes the base dir, the assets opened before Load included, so a second
// gostack on the same base dir, another container on the same volume or the
// new one of a rolling update, stops before it loads, sweeps or saves anything.
//
// It returns an error wrapping [ErrLocked] when another process holds the lock.
// A base dir where the lock cannot be taken at all, such as a read-only one
// with no lock file in it, or a file system without flock, is logged and is no
// error, so gostack still starts there as it did before the lock: a save to a
// read-only one fails and health says so. A platform without flock takes no
// lock. Persistence off takes none either.
func (e *Engine) Lock() error {
	if e.dir == "" {
		return nil
	}

	path := filepath.Join(e.dir, lockName)

	f, err := openLock(e.dir)
	if err != nil {
		e.log.Warn("persist: the base dir lock could not be taken, so a second gostack on it is not refused",
			"file", path, "error", err)

		return nil
	}

	err = lockFile(f)
	switch {
	case errors.Is(err, ErrLocked):
		_ = f.Close()

		return fmt.Errorf("%w: %s is locked; stop the gostack using %s, or give this one a base dir of its own",
			ErrLocked, path, e.dir)
	case err != nil:
		_ = f.Close()

		e.log.Warn("persist: the base dir lock could not be taken, so a second gostack on it is not refused",
			"file", path, "error", err)

		return nil
	default:
	}

	e.mu.Lock()
	e.lock = f
	e.mu.Unlock()

	return nil
}

// Unlock releases the lock Lock took. It does nothing when Lock took none.
func (e *Engine) Unlock() {
	e.mu.Lock()
	f := e.lock
	e.lock = nil
	e.mu.Unlock()

	if f != nil {
		_ = f.Close()
	}
}

// openLock opens the lock file in dir, through an os.Root so that a link
// cannot put it outside, and makes dir and the file when they are missing. A
// lock file that exists in a dir it cannot write to is opened to read, which
// still takes the lock.
func openLock(dir string) (*os.File, error) {
	err := os.MkdirAll(dir, dirMode)
	if err != nil {
		return nil, fmt.Errorf("make the base dir: %w", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open the base dir: %w", err)
	}

	defer func() { _ = root.Close() }()

	f, err := root.OpenFile(lockName, os.O_RDWR|os.O_CREATE, fileMode)
	if err == nil {
		return f, nil
	}

	f, readErr := root.Open(lockName)
	if readErr != nil {
		return nil, fmt.Errorf("open the lock file: %w", err)
	}

	return f, nil
}
