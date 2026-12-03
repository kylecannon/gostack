package main_test

import (
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tree maps every regular file under dir, by its path in dir, to its bytes.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()

	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}

		data, readErr := os.ReadFile(path)
		require.NoError(t, readErr)

		rel, relErr := filepath.Rel(dir, path)
		require.NoError(t, relErr)

		files[rel] = string(data)

		return nil
	})
	require.NoError(t, err)

	return files
}

// stopGostack ends g with SIGTERM and waits for a clean exit.
func stopGostack(t *testing.T, g *gostack) {
	t.Helper()

	require.NoError(t, g.cmd.Process.Signal(syscall.SIGTERM))

	select {
	case err := <-g.exited:
		require.NoError(t, err, "SIGTERM ends gostack cleanly")
	case <-time.After(startDeadline):
		t.Fatal("gostack did not exit after SIGTERM")
	}
}

// Test_gostack_refuses_a_second_process_on_a_base_dir runs a second gostack
// on the base dir a running one holds, after planting what a start removes: a
// state temp file a crash left and an orphaned S3 body. The second exits
// non-zero, says why, and changes nothing on disk; the first keeps serving.
func Test_gostack_refuses_a_second_process_on_a_base_dir(t *testing.T) {
	dir := t.TempDir()
	env := []string{"PERSIST_BASE_DIR=" + dir, "PERSIST_S3=1", "PERSIST_SQS=1"}

	first := startGostack(t, env...)
	first.s3OK(t, http.MethodPut, "/bucket", nil)
	first.s3OK(t, http.MethodPut, "/bucket/key", []byte("kept"))

	status, body := first.do(t, http.MethodPost, "/_gostack/state/save", "")
	require.Equal(t, http.StatusOK, status, body)

	orphan := filepath.Join(dir, "s3", "assets", ".gostack", "blobs", "ab", "ab"+"0123456789abcdef0123456789abcd")
	require.NoError(t, os.MkdirAll(filepath.Dir(orphan), 0o750))
	require.NoError(t, os.WriteFile(orphan, []byte("orphan"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "s3", "store.json.tmp-crashed"), []byte("partial"), 0o600))

	before := tree(t, dir)

	second := exec.CommandContext(t.Context(), binary)
	second.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), envListenAnyPort}, env...)

	out, err := second.CombinedOutput()

	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "the second gostack fails at start:\n%s", out)
	assert.NotZero(t, exit.ExitCode())
	assert.Contains(t, string(out), "another gostack process is using the base dir")
	assert.Contains(t, string(out), filepath.Join(dir, ".gostack.lock"))
	assert.NotContains(t, string(out), "gostack listening", "it stops before it serves")

	assert.Equal(t, before, tree(t, dir), "the second process deleted and wrote nothing")

	got, _ := first.s3OK(t, http.MethodGet, "/bucket/key", nil)
	assert.Equal(t, "kept", string(got), "the first keeps serving")

	stopGostack(t, first)

	// The lock goes with the process that held it.
	third := startGostack(t, env...)
	got, _ = third.s3OK(t, http.MethodGet, "/bucket/key", nil)
	assert.Equal(t, "kept", string(got))
}

// Test_gostack_leaves_a_newer_state_file_alone starts gostack on an S3 state
// file a newer gostack wrote, beside a body it names. The file is left byte
// for byte, the body stays, S3 answers from memory without saving, and health
// says S3 is not persisted.
func Test_gostack_leaves_a_newer_state_file_alone(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "s3", "store.json")
	newer := `{"v":2,"data":{"buckets":"a shape this build cannot decode"}}`
	body := filepath.Join(dir, "s3", "assets", ".gostack", "blobs", "cd", "cd"+"0123456789abcdef0123456789abcd")

	require.NoError(t, os.MkdirAll(filepath.Dir(body), 0o750))
	require.NoError(t, os.WriteFile(state, []byte(newer), 0o600))
	require.NoError(t, os.WriteFile(body, []byte("body"), 0o600))

	g := startGostack(t, "PERSIST_BASE_DIR="+dir, "PERSIST_S3=1", envFrequency)
	assert.False(t, g.s3Persisted(t))
	assert.Contains(t, g.stderr.String(), "written by a newer gostack")
	assert.Contains(t, g.stderr.String(), state)
	assert.Contains(t, g.stderr.String(), "version=2")

	g.s3OK(t, http.MethodPut, "/bucket", nil)
	g.s3OK(t, http.MethodPut, "/bucket/key", []byte("mem"))
	got, _ := g.s3OK(t, http.MethodGet, "/bucket/key", nil)
	assert.Equal(t, "mem", string(got), "S3 answers")

	stopGostack(t, g)

	saved, err := os.ReadFile(state)
	require.NoError(t, err)
	assert.Equal(t, newer, string(saved), "the newer file is byte-identical")
	assert.FileExists(t, body, "the body it names is kept")

	moved, err := filepath.Glob(state + ".unloadable-*")
	require.NoError(t, err)
	assert.Empty(t, moved, "nothing is moved aside")
}
