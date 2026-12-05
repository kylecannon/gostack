package container_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// entry is one tar entry as the tests compare it.
type entry struct {
	name string
	mode int64
	kind byte
	body string
}

func readTar(t *testing.T, r io.ReadCloser) []entry {
	t.Helper()

	defer func() { require.NoError(t, r.Close()) }()

	var out []entry

	tr := tar.NewReader(r)

	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}

		require.NoError(t, err)

		body, err := io.ReadAll(tr)
		require.NoError(t, err)

		out = append(out, entry{name: h.Name, mode: h.Mode, kind: h.Typeflag, body: string(body)})
	}
}

// TestFile: one file, with a directory entry for each parent.
func TestFile(t *testing.T) {
	got := readTar(t, container.File("var/rapid/init", 0o755, strings.NewReader("bin"), 3))

	assert.Equal(t, []entry{
		{name: "var/", mode: 0o755, kind: tar.TypeDir},
		{name: "var/rapid/", mode: 0o755, kind: tar.TypeDir},
		{name: "var/rapid/init", mode: 0o755, kind: tar.TypeReg, body: "bin"},
	}, got)
}

// TestZip: a zip's directories and files, made readable by every user, with
// a name that climbs out of the archive kept inside it.
func TestZip(t *testing.T) {
	var buf bytes.Buffer

	z := zip.NewWriter(&buf)

	_, err := z.Create("lib/")
	require.NoError(t, err)

	h := &zip.FileHeader{Name: "lib/mod.py"}
	h.SetMode(0o600)
	w, err := z.CreateHeader(h)
	require.NoError(t, err)
	_, err = w.Write([]byte("x = 1"))
	require.NoError(t, err)

	w, err = z.Create("../escape.py")
	require.NoError(t, err)
	_, err = w.Write([]byte("y"))
	require.NoError(t, err)
	require.NoError(t, z.Close())

	got := readTar(t, container.Zip(bytes.NewReader(buf.Bytes()), int64(buf.Len())))

	assert.Equal(t, []entry{
		{name: "lib/", mode: 0o755, kind: tar.TypeDir},
		{name: "lib/mod.py", mode: 0o644, kind: tar.TypeReg, body: "x = 1"},
		{name: "escape.py", mode: 0o666, kind: tar.TypeReg, body: "y"},
	}, got)
}

// TestZipBroken: a stream of something that is not a zip fails its reader.
func TestZipBroken(t *testing.T) {
	r := container.Zip(strings.NewReader("not a zip"), 9)

	defer func() { _ = r.Close() }()

	_, err := io.ReadAll(r)
	require.Error(t, err)
}
