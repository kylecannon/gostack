package persist

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

// lockName is the file, in the base dir and in each persisted service's dir,
// that the process using that dir holds an exclusive lock on.
const lockName = ".gostack.lock"

// ErrLocked is wrapped by the error [Engine.Lock] returns when another process
// holds the base dir or a service's dir.
var ErrLocked = errors.New("another gostack process is using the data dir")

// errNoLock is wrapped by the error a lock fails with where none can be taken
// and none is needed: a dir this process cannot write to, which it cannot
// sweep or save in either, or a file system without flock.
var errNoLock = errors.New("no lock can be taken here")

// Lock takes the base dir and the dir of every registered service for this
// process: an exclusive lock on <base>/.gostack.lock, then on
// <base>/<service>/.gostack.lock for each service in name order, making the
// dirs and files when they are missing. A volume can be mounted at a service's
// dir alone, as at /persisted-data/s3, so two containers with their own base
// dirs can share one service's dir; its own lock is what keeps them apart. The
// locks are held until Unlock or the end of the process, which the kernel ends
// them at however the process ends. Lock comes after Register and before
// anything reads or writes the base dir, the assets opened before Load
// included, so a second gostack on the same dirs, another container on the
// same volume or the new one of a rolling update, stops before it loads,
// sweeps or saves anything.
//
// It returns an error wrapping [ErrLocked], and holds no lock, when another
// process holds any of them. A dir this process cannot write to, read only or
// another user's with no lock file in it, and a file system without flock, are
// logged and take no lock: nothing is swept or saved there, or no lock exists to
// take. Any other failure, such as a link that leaves the base dir or a lock
// file this process cannot open, turns off loading and saving for the service
// whose dir it is, and for every service when it is the base dir's, as an
// unsafe state file does (see [ErrUnsafe]). A platform without flock, and
// persistence off, take no lock.
func (e *Engine) Lock() error {
	if e.dir == "" || !lockSupported {
		return nil
	}

	e.mu.Lock()
	names := slices.Sorted(maps.Keys(e.services))
	e.mu.Unlock()

	var held []*os.File

	release := func() {
		for _, f := range held {
			_ = f.Close()
		}
	}

	f, err := openBaseLock(e.dir)
	if err == nil {
		err = lockFile(f)
	}

	ok, err := e.locked(f, err, "")
	if errors.Is(err, ErrLocked) {
		return err
	}

	if ok {
		held = append(held, f)
	}

	// A base dir that is unsafe has turned every service off.
	if err == nil {
		for _, name := range names {
			f, err = openServiceLock(e.dir, name)
			if err == nil {
				err = lockFile(f)
			}

			ok, err = e.locked(f, err, name)
			if err != nil {
				release()

				return err
			}

			if ok {
				held = append(held, f)
			}
		}
	}

	e.mu.Lock()
	e.locks = append(e.locks, held...)
	e.mu.Unlock()

	return nil
}

// locked ends the attempt to lock service's dir, the base dir when service is
// "", which opened f and failed with err, and reports whether f holds the
// lock: it does when err is nil. Otherwise it closes f. On [ErrLocked] it
// returns the error, naming the file. A dir where no lock can be taken is
// logged, and is no error. Any other failure turns the service off, or every
// service, and is an error only for the base dir.
func (e *Engine) locked(f *os.File, err error, service string) (bool, error) {
	if err == nil {
		return true, nil
	}

	if f != nil {
		_ = f.Close()
	}

	path := filepath.Join(e.dir, service, lockName)

	switch {
	case errors.Is(err, ErrLocked):
		return false, fmt.Errorf("%w: %s is locked; stop the gostack using it, or give this one a base dir of its own",
			ErrLocked, path)
	case errors.Is(err, errNoLock):
		e.log.Warn("persist: no lock can be taken on the dir, so a second gostack on it is not refused",
			"file", path, "error", err)

		return false, nil
	case service == "":
		e.log.Error("persist: the base dir lock could not be taken, so no service is loaded or saved until restart",
			"file", path, "error", err)

		e.mu.Lock()
		names := slices.Sorted(maps.Keys(e.services))
		e.mu.Unlock()

		for _, name := range names {
			e.markUnsafe(name, fmt.Errorf("lock %s: %w", path, err))
		}

		return false, err
	default:
		e.log.Error("persist: the service's dir lock could not be taken, so it is neither loaded nor saved until restart",
			"service", service, "file", path, "error", err)
		e.markUnsafe(service, fmt.Errorf("lock %s: %w", path, err))

		return false, nil
	}
}

// Unlock releases the locks Lock took. It does nothing when Lock took none.
func (e *Engine) Unlock() {
	e.mu.Lock()
	held := e.locks
	e.locks = nil
	e.mu.Unlock()

	for _, f := range held {
		_ = f.Close()
	}
}

// openBaseLock opens the lock file in the base dir, making the dir when it is
// missing, through an os.Root so that a link cannot put it outside.
func openBaseLock(dir string) (*os.File, error) {
	err := os.MkdirAll(dir, dirMode)
	if err != nil {
		return nil, noLockIfUnwritable(fmt.Errorf("make the base dir: %w", err))
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open the base dir: %w", err)
	}

	defer func() { _ = root.Close() }()

	return openLock(root)
}

// openServiceLock opens the lock file in the dir of service under the base
// dir, making the dir when it is missing. Both are opened through an os.Root on
// the base dir, so a service dir that is a link leaving it fails. A base dir
// that is missing, which the base dir's lock could not make, holds nothing to
// sweep or save.
func openServiceLock(base, service string) (*os.File, error) {
	root, err := os.OpenRoot(base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: open the base dir: %w", errNoLock, err)
	}

	if err != nil {
		return nil, fmt.Errorf("open the base dir: %w", err)
	}

	defer func() { _ = root.Close() }()

	err = root.MkdirAll(service, dirMode)
	if err != nil {
		return nil, noLockIfUnwritable(fmt.Errorf("make the service dir: %w", err))
	}

	sub, err := root.OpenRoot(service)
	if err != nil {
		return nil, fmt.Errorf("open the service dir: %w", err)
	}

	defer func() { _ = sub.Close() }()

	return openLock(sub)
}

// openLock opens the lock file in root, and makes it when it is missing. A lock
// file that exists in a dir this process cannot write to is opened to read,
// which still takes the lock. A dir that cannot be written to and holds no lock
// file is one where no lock can be taken (see errNoLock); a lock file that
// exists and cannot be opened at all is a failure, since another user's
// gostack may hold it.
func openLock(root *os.Root) (*os.File, error) {
	f, err := root.OpenFile(lockName, os.O_RDWR|os.O_CREATE, fileMode)
	if err == nil {
		return f, nil
	}

	f, readErr := root.Open(lockName)
	if readErr == nil {
		return f, nil
	}

	err = fmt.Errorf("open the lock file: %w", err)
	if errors.Is(readErr, fs.ErrNotExist) {
		return nil, noLockIfUnwritable(err)
	}

	return nil, err
}

// noLockIfUnwritable wraps err with errNoLock when it is a failure to write: a
// dir this process has no permission to write to, or a read-only file system.
func noLockIfUnwritable(err error) error {
	if errors.Is(err, fs.ErrPermission) || readOnlyFS(err) {
		return fmt.Errorf("%w: %w", errNoLock, err)
	}

	return err
}
