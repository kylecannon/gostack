package main_test

import (
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_gostack_startup_line pins what the binary prints before "Ready.": one
// line naming gostack and its version, and none of LocalStack's notices,
// with and without a LocalStack token.
func Test_gostack_startup_line(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		// quiet means the process must not print the startup line.
		quiet bool
	}{
		{name: "no token"},
		{name: "auth token", env: []string{"LOCALSTACK_AUTH_TOKEN=token"}},
		{name: "api key", env: []string{"LOCALSTACK_API_KEY=key"}},
		// The supervisor runs its child with SUPERVISOR_PID set. The child
		// stays quiet so the line appears once per container. The PID names
		// this test process, never PID 1, so a stray restart request cannot
		// signal a container's init.
		{name: "supervised child", env: []string{"SUPERVISOR_PID=" + strconv.Itoa(os.Getpid())}, quiet: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := startGostack(t, tt.env...)

			require.Eventually(t, func() bool {
				return strings.Contains(g.stdout.String(), "Ready.\n")
			}, startDeadline, poll, "Ready. never appeared on stdout:\n%s", g.stdout.String())

			out := g.stdout.String()

			want := "gostack " + smokeVersion + "\nReady.\n"
			if tt.quiet {
				want = "Ready.\n"
			}

			assert.Equal(t, want, out)

			for _, banned := range []string{"WARNING", "Community", "localstack.cloud", "localstack-pro", "LocalStack"} {
				assert.NotContains(t, out, banned)
				assert.NotContains(t, g.stderr.String(), banned)
			}
		})
	}
}
