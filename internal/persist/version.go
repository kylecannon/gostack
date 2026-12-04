package persist

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Versioned is a [Snapshotter] whose snapshot is a JSON object with a "v"
// member, the version of its format. Load reads that version and leaves a file
// of a version newer than the service reads where it is: the service runs
// without saving until restart, so a later gostack's data is never moved aside
// or replaced by an older one. Every gostack service implements it, and writes
// "v" first.
type Versioned interface {
	// SnapshotVersion returns the newest snapshot version the service reads.
	SnapshotVersion() int
}

// headSize is how much of a state file Load reads to tell its version and
// whether it is localstack-persist's before Restore.
const headSize = 256

// maxVersionDigits is the most digits of a version that is parsed: a longer
// one is larger than any version a service reads.
const maxVersionDigits = 18

// bom is the UTF-8 byte order mark, which an editor may put ahead of the JSON.
var bom = []byte{0xEF, 0xBB, 0xBF}

var (
	// versionHead matches the head of a gostack snapshot, {"v":N followed by the
	// next member or the end of the object, and captures N.
	versionHead = regexp.MustCompile(`^\s*\{\s*"v"\s*:\s*(\d+)\s*[,}]`)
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
	file string
	// version is the file's version as it is written, which may be too large
	// for an int.
	version string
	reads   int
}

func (e *newerError) Error() string {
	return fmt.Sprintf("%s was written by a newer gostack: snapshot version %s, this build reads up to %d",
		e.file, e.version, e.reads)
}

// checkHead reads the head of the state file r, named file, and returns an
// error when the file is localstack-persist's or, by a {"v":N head, a newer
// gostack's, which s must not be given. r is left at its start. A newer file
// whose head says nothing, with "v" later in it or a version too long for the
// head, fails Restore, which reads the version too, and scanNewer finds it
// then.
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

	head := bytes.TrimPrefix(buf[:n], bom)

	if localstackPersistHead.Match(head) {
		return fmt.Errorf("%s: %w", file, errLocalstackPersist)
	}

	v, versioned := s.(Versioned)
	m := versionHead.FindSubmatch(head)

	if !versioned || m == nil {
		return nil
	}

	newer := newerThan(string(m[1]), file, v.SnapshotVersion())
	if newer != nil {
		return newer
	}

	return nil
}

// scanNewer reads the whole of the state file, which failed to restore, for a
// "v" member of its top-level object, wherever it is, and returns a newerError
// when that version is newer than s reads. It returns nil for a file that is
// not a JSON object with an integer "v", or that cannot be read: that file
// failed for another reason, and is moved aside. Only a file that failed reads
// it, so a load pays for it only then.
func scanNewer(root *os.Root, file string, s Snapshotter) *newerError {
	v, versioned := s.(Versioned)
	if !versioned {
		return nil
	}

	f, err := root.Open(file)
	if err != nil {
		return nil
	}

	defer func() { _ = f.Close() }()

	br := bufio.NewReader(f)

	head, _ := br.Peek(len(bom))
	if bytes.Equal(head, bom) {
		_, _ = br.Discard(len(bom))
	}

	// Services write with invalid UTF-8 allowed, so skipping what comes before
	// "v" must not stop at it, nor at a repeated name.
	dec := jsontext.NewDecoder(br, jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))

	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != '{' {
		return nil
	}

	for {
		tok, err = dec.ReadToken()
		if err != nil || tok.Kind() != '"' {
			return nil
		}

		if tok.String() != "v" {
			if dec.SkipValue() != nil {
				return nil
			}

			continue
		}

		val, err := dec.ReadValue()
		if err != nil || val.Kind() != '0' {
			return nil
		}

		return newerThan(string(val), file, v.SnapshotVersion())
	}
}

// newerThan returns a newerError when the JSON number version is an integer
// above reads, and nil otherwise.
func newerThan(version, file string, reads int) *newerError {
	if version == "" || strings.Trim(version, "0123456789") != "" {
		return nil
	}

	if len(version) <= maxVersionDigits {
		// Digits alone, at most 18 of them, so it always parses.
		n, _ := strconv.ParseInt(version, 10, 64)
		if n <= int64(reads) {
			return nil
		}
	}

	return &newerError{file: file, version: version, reads: reads}
}
