package lambda

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/kylecannon/gostack/internal/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_dockerFlagsOf reads each flag LocalStack's parse_additional_flags
// takes, in its long, short, = and abbreviated forms.
func Test_dockerFlagsOf(t *testing.T) {
	envFile := filepath.Join(t.TempDir(), "env")
	require.NoError(t, os.WriteFile(envFile, []byte("# c\nA=file\n\nB=file\n"), 0o600))

	composeFile := filepath.Join(t.TempDir(), "compose")
	require.NoError(t, os.WriteFile(composeFile, []byte("export B=\"compose\"\nC=x #note\nBARE\n"), 0o600))

	f, err := dockerFlagsOf("--env-file " + envFile + " --compose-env-file=" + composeFile +
		` -e A=flag -eD=1 --env "E=two words" -e F ` +
		"--ulimit nofile=1024:1024 --ulimit nproc=742 --ulimit nofile=2048 " +
		"--add-host db:10.0.0.9 -l team=a --label =skipped -u 1000 --priv --network=net " +
		"--platform linux/arm64 -p 8080:80 -p 0.0.0.0:9000-9001:53/udp -v /host:/ctr:ro -v %bad " +
		"--dns 10.0.0.2")
	require.NoError(t, err)

	assert.Equal(t, map[string]string{
		"A": "flag", "B": "compose", "C": "x", "D": "1", "E": "two words", "F": "",
	}, f.env)
	assert.Equal(t, []container.Ulimit{
		{Name: "nofile", Soft: 2048, Hard: 2048}, {Name: "nproc", Soft: 742, Hard: 742},
	}, f.ulimits)
	assert.Equal(t, []string{"db:10.0.0.9"}, f.extraHosts)
	assert.Equal(t, map[string]string{"team": "a"}, f.labels)
	assert.Equal(t, "1000", f.user)
	assert.True(t, f.privileged)
	assert.Equal(t, "net", f.network)
	assert.Equal(t, &container.Platform{OS: "linux", Arch: "arm64"}, f.platform)
	assert.Equal(t, []container.PortBinding{
		{HostPort: "8080", ContainerPort: 80, Protocol: "tcp"},
		{HostPort: "9000-9001", ContainerPort: 53, Protocol: "udp"},
	}, f.ports)
	assert.Equal(t, []string{"/host:/ctr"}, f.binds)
	assert.Equal(t, []netip.Addr{netip.MustParseAddr("10.0.0.2")}, f.dns)
}

// Test_dockerFlagsOf_ulimits reads the flags test_runtime_ulimits sets.
func Test_dockerFlagsOf_ulimits(t *testing.T) {
	f, err := dockerFlagsOf("--ulimit nofile=1024:1024 --ulimit nproc=742:742 --ulimit core=10737418240 " +
		"--ulimit stack=8388608:-1 --ulimit memlock=65536:65536")
	require.NoError(t, err)
	assert.Equal(t, []container.Ulimit{
		{Name: "nofile", Soft: 1024, Hard: 1024},
		{Name: "nproc", Soft: 742, Hard: 742},
		{Name: "core", Soft: 10737418240, Hard: 10737418240},
		{Name: "stack", Soft: 8388608, Hard: -1},
		{Name: "memlock", Soft: 65536, Hard: 65536},
	}, f.ulimits)
}

// Test_dockerFlagsOf_empty:no flags is no change.
func Test_dockerFlagsOf_empty(t *testing.T) {
	f, err := dockerFlagsOf("  ")
	require.NoError(t, err)
	assert.Equal(t, &dockerFlags{}, f)
}

// Test_dockerFlagsOf_refused: what parse_additional_flags refuses, gostack
// refuses.
func Test_dockerFlagsOf_refused(t *testing.T) {
	for _, give := range []string{
		"invalid_flags", "--unknown x", "-x 1", "-e", "--privileged=yes", "--platform linux/s390x",
		"--ulimit nofile=a", "-p 80", "-p a:80", "--add-host nocolon", "--dns not-an-ip",
		"--env-file /nonexistent/env", `-e "open`, `-e x\`,
	} {
		t.Run(give, func(t *testing.T) {
			_, err := dockerFlagsOf(give)
			require.Error(t, err)
		})
	}
}

// Test_shellSplit splits as Python's shlex.split.
func Test_shellSplit(t *testing.T) {
	tests := []struct {
		give string
		want []string
	}{
		{give: `a  b`, want: []string{"a", "b"}},
		{give: `-e 'A=x y' -e "B=\"q\" \n"`, want: []string{"-e", "A=x y", "-e", `B="q" \n`}},
		{give: `a\ b ''`, want: []string{"a b", ""}},
		{give: `x"y z"w`, want: []string{"xy zw"}},
	}

	for _, tt := range tests {
		got, err := shellSplit(tt.give)
		require.NoError(t, err)
		assert.Equal(t, tt.want, got, tt.give)
	}
}

// Test_traceHeader reads a caller's header as trace_header.py does.
func Test_traceHeader(t *testing.T) {
	assert.Equal(t, "Root=1-a-b;Parent=p;Sampled=1;Lineage=l:1;Extra=e",
		traceHeader(" Root=1-a-b;Sampled=0;Parent=p;Lineage=l:1;Self=s;Extra=e "))
	assert.Regexp(t, `^Root=1-[0-9a-f]+-[0-9a-f]{24};Parent=[0-9a-f]{16};Sampled=1$`, traceHeader("Root=1-a-b;broken"),
		"a field without = makes the header malformed")
	assert.Regexp(t, `^Root=1-a-b;Parent=[0-9a-f]{16};Sampled=1$`, traceHeader("Root=1-a-b"))
}
