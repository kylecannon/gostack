//go:build !unix

package persist

import "os"

// lockFile takes no lock where flock does not exist.
func lockFile(*os.File) error {
	return nil
}
