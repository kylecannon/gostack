//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris)

package persist

import "os"

// lockSupported is false where flock does not exist: Lock takes no lock.
const lockSupported = false

// lockFile takes no lock where flock does not exist.
func lockFile(*os.File) error {
	return nil
}

// readOnlyFS reports false: Lock takes no lock here, so it never asks.
func readOnlyFS(error) bool {
	return false
}
