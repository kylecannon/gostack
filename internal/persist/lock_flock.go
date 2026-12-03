//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package persist

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// lockSupported is true where flock exists.
const lockSupported = true

// lockFile takes an exclusive flock on f without waiting. It returns
// [ErrLocked] when another open file holds it, and an error wrapping errNoLock
// when the file system has no flock, or takes none on a file opened only to
// read, as NFS does.
func lockFile(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)

	switch {
	case err == nil:
		return nil
	case errors.Is(err, unix.EWOULDBLOCK):
		return ErrLocked
	case errors.Is(err, unix.ENOLCK), errors.Is(err, unix.EOPNOTSUPP), errors.Is(err, unix.ENOTSUP),
		errors.Is(err, unix.ENOSYS), errors.Is(err, unix.EBADF):
		return fmt.Errorf("%w: flock: %w", errNoLock, err)
	default:
		return fmt.Errorf("flock: %w", err)
	}
}

// readOnlyFS reports whether err is a write to a read-only file system.
func readOnlyFS(err error) bool {
	return errors.Is(err, unix.EROFS)
}
