package main_test

import (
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
	}{
		{name: "no token"},
		{name: "auth token", env: []string{"LOCALSTACK_AUTH_TOKEN=token"}},
		{name: "api key", env: []string{"LOCALSTACK_API_KEY=key"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := startGostack(t, tt.env...)

			require.Eventually(t, func() bool {
				return strings.Contains(g.stdout.String(), "Ready.\n")
			}, startDeadline, poll, "Ready. never appeared on stdout:\n%s", g.stdout.String())

			out := g.stdout.String()

			assert.True(t, strings.HasPrefix(out, "gostack "+smokeVersion+"\n"), "stdout: %q", out)
			assert.Equal(t, 1, strings.Count(out, "gostack "+smokeVersion+"\n"))

			for _, banned := range []string{"WARNING", "Community", "localstack.cloud", "localstack-pro", "LocalStack Pro"} {
				assert.NotContains(t, out, banned)
			}
		})
	}
}
