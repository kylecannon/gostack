package persist

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
)

// Versioned is a [Snapshotter] whose snapshot opens with {"v":N, the version of
// its format. Load reads that version before Restore sees the file, and leaves
// a file of a version newer than the service reads where it is: the service
// runs without saving until restart, so a later gostack's data is never moved
// aside or replaced by an older one. Every gostack service implements it.
type Versioned interface {
	// SnapshotVersion returns the newest snapshot version the service reads.
	SnapshotVersion() int
}

// headSize is how much of a state file Load reads to tell its version and
// whether it is localstack-persist's.
const headSize = 256

var (
	// versionHead matches the head of a gostack snapshot, {"v":N followed by the
	// next member or the end of the object, and captures N.
	versionHead = regexp.MustCompile(`^\s*\{\s*"v"\s*:\s*(\d{1,9})\s*[,}]`)
	// localstackPersistHead matches the head of a localstack-persist store.json:
	// the same {"v":1,"data":...} envelope, around jsonpickle's flattened state,
	// whose objects open with a "py/" tag such as "py/object".
	localstackPersistHead = regexp.MustCompile(`^\s*\{\s*"v"\s*:\s*\d+\s*,\s*"data"\s*:\s*\{\s*"py/`)
)

// errLocalstackPersist is the reason a state file that localstack-persist
// wrote fails to load.
var errLocalstackPersist = errors.New(
	"the file looks like localstack-persist data (jsonpickle), which gostack cannot read")

// newerError is the reason a state file written by a newer gostack is left
// where it is and its service is neither loaded nor saved.
type newerError struct {
	file    string
	version int
	reads   int
}

func (e *newerError) Error() string {
	return fmt.Sprintf("%s was written by a newer gostack: snapshot version %d, this build reads up to %d",
		e.file, e.version, e.reads)
}

// checkHead reads the head of the state file r, named file, and returns an
// error when the file is localstack-persist's or a newer gostack's, which s
// must not be given. r is left at its start.
func checkHead(r io.ReadSeeker, file string, s Snapshotter) error {
	var buf [headSize]byte

	n, err := io.ReadFull(r, buf[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("read %s: %w", file, err)
	}

	_, err = r.Seek(0, io.SeekStart)
	if err != nil {
		return fmt.Errorf("read %s: %w", file, err)
	}

	head := buf[:n]

	if localstackPersistHead.Match(head) {
		return fmt.Errorf("%s: %w", file, errLocalstackPersist)
	}

	v, versioned := s.(Versioned)
	m := versionHead.FindSubmatch(head)

	if !versioned || m == nil {
		return nil
	}

	// At most nine digits, so it always fits.
	version, _ := strconv.Atoi(string(m[1]))
	if version > v.SnapshotVersion() {
		return &newerError{file: file, version: version, reads: v.SnapshotVersion()}
	}

	return nil
}
