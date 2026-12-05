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

// osLinux is Docker's name of Linux.
const osLinux = "linux"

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
	assert.Equal(t, &container.Platform{OS: osLinux, Arch: archARM}, f.platform)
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

// Test_dockerFlagsOf_empty: no flags is no change.
func Test_dockerFlagsOf_empty(t *testing.T) {
	f, err := dockerFlagsOf("  ")
	require.NoError(t, err)
	assert.Equal(t, &dockerFlags{}, f)
}

// Test_dockerFlagsOf_platform: --platform is passed to Docker as written,
// os[/arch[/variant]], whatever it names; an empty one is none.
func Test_dockerFlagsOf_platform(t *testing.T) {
	tests := []struct {
		give string
		want *container.Platform
	}{
		{give: "--platform linux/s390x", want: &container.Platform{OS: osLinux, Arch: "s390x"}},
		{give: "--platform linux/arm/v7", want: &container.Platform{OS: osLinux, Arch: "arm", Variant: "v7"}},
		{give: "--platform windows", want: &container.Platform{OS: "windows"}},
		{give: "--platform=", want: nil},
	}

	for _, tt := range tests {
		f, err := dockerFlagsOf(tt.give)
		require.NoError(t, err, tt.give)
		assert.Equal(t, tt.want, f.platform, tt.give)
	}
}

// Test_dockerFlagsOf_addHost: a later --add-host of a host replaces the
// earlier in its place, as parse_additional_flags's dict keeps it.
func Test_dockerFlagsOf_addHost(t *testing.T) {
	f, err := dockerFlagsOf("--add-host a:1.1.1.1 --add-host b:2.2.2.2 --add-host a:3.3.3.3")
	require.NoError(t, err)
	assert.Equal(t, []string{"a:3.3.3.3", "b:2.2.2.2"}, f.extraHosts)
}

// Test_dockerFlagsOf_dashValue: a flag's value may start with - only where
// argparse reads the word as a value: a negative number, - alone, or a word
// with a blank that names no flag.
func Test_dockerFlagsOf_dashValue(t *testing.T) {
	f, err := dockerFlagsOf(`-u -1 -l - -e "-x y" -e "--help x"`)
	require.NoError(t, err)
	assert.Equal(t, "-1", f.user)
	assert.Equal(t, map[string]string{"-x y": "", "--help x": ""}, f.env)
	assert.Equal(t, map[string]string{"-": ""}, f.labels)
}

// Test_dockerFlagsOf_envFileBareKey: a bare KEY in an env file takes
// gostack's own value of it, and is skipped when gostack has none.
func Test_dockerFlagsOf_envFileBareKey(t *testing.T) {
	t.Setenv("GOSTACK_TEST_BARE", "from-gostack")
	t.Setenv("GOSTACK_TEST_EMPTY", "")

	envFile := filepath.Join(t.TempDir(), "env")
	require.NoError(t, os.WriteFile(envFile,
		[]byte("GOSTACK_TEST_BARE\nGOSTACK_TEST_EMPTY\nGOSTACK_TEST_NONE\nSET=\n"), 0o600))

	f, err := dockerFlagsOf("--env-file " + envFile)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"GOSTACK_TEST_BARE": "from-gostack", "SET": ""}, f.env)
}

// Test_dockerFlagsOf_refused: what parse_additional_flags refuses, gostack
// refuses.
func Test_dockerFlagsOf_refused(t *testing.T) {
	for _, give := range []string{
		"invalid_flags", "--unknown x", "-x 1", "-e", "--privileged=yes", "--p x",
		"--ulimit nofile=a", "-p 80", "-p a:80", "--add-host nocolon", "--dns not-an-ip",
		"--env-file /nonexistent/env", `-e "open`, `-e x\`,
		// A value that argparse reads as a flag leaves the flag before it
		// without one.
		"-e -x=1", "--user --privileged", "-u --priv", "-e -ux", `-e "-ux y"`, "-l --", "-u -1x",
		// argparse's own -h and --help, and - before =, name flags too.
		`-e "-h x"`, `-e "-=a b"`, `-e "--h=a b"`,
		// Docker refuses a platform with an empty part or a fourth one.
		"--platform /arm64", "--platform linux/amd64/", "--platform linux//v7", "--platform a/b/c/d",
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
	assert.Regexp(t, `^Root=1-[0-9a-f]+-[0-9a-f]{24};Parent=[0-9a-f]{16};Sampled=1$`, traceHeader("Root=1-a-b;Sampled"),
		"so does Sampled without =")
	assert.Regexp(t, `^Root=1-a-b;Parent=[0-9a-f]{16};Sampled=1$`, traceHeader("Root=1-a-b"))
	assert.Regexp(t, `^Root=1-a-b;Parent=[0-9a-f]{16};Sampled=1$`, traceHeader("Root=1-a-b;Self"),
		"Self without = is skipped")
	assert.Equal(t, "Parent=p;Sampled=1", traceHeader("Root=;Parent=p"), "an empty Root stays empty")
	assert.Equal(t, "Root=r;Sampled=1;Lineage=", traceHeader("Root=r;Parent=;Lineage="),
		"an empty Parent stays empty and an empty Lineage is written")
	assert.Equal(t, "Root=r;Parent=p;Sampled=1;A=3;B=2", traceHeader("Root=r;Parent=p;A=1;B=2;A=3"),
		"a repeated key keeps its first place and its last value")
}

// Test_trace_queued: an Event invocation reads its header back from what
// LocalStack queued, which leaves out an empty Parent, so one is made; an
// empty Root stays left out and a given Parent stays.
func Test_trace_queued(t *testing.T) {
	assert.Regexp(t, `^Root=r;Parent=[0-9a-f]{16};Sampled=1$`, parseTrace("Root=r;Parent=").queued().header())
	assert.Regexp(t, `^Parent=[0-9a-f]{16};Sampled=1$`, parseTrace("Root=;Parent=").queued().header())
	assert.Equal(t, "Root=r;Parent=p;Sampled=1", parseTrace("Root=r;Parent=p").queued().header())
	assert.Equal(t, "Root=r;Sampled=1", parseTrace("Root=r;Parent=").header(),
		"a RequestResponse invocation keeps the empty Parent left out")
}
