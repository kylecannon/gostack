package lambda_test

import (
	"encoding/json"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/container"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// armArch is Lambda's and Docker's name of the ARM architecture.
const armArch = "arm64"

// TestInvokeDockerFlags: LAMBDA_DOCKER_FLAGS reaches the container, its -e
// over the function's own variables and its --network over
// LAMBDA_DOCKER_NETWORK; LAMBDA_INIT_USER and
// LAMBDA_LIMITS_MAX_FUNCTION_PAYLOAD_SIZE_BYTES reach lambda-runtime-init;
// localhost.localstack.cloud names gostack.
func TestInvokeDockerFlags(t *testing.T) {
	fake := newFakeEngine()
	_, c, _ := newInvokerTuned(t, fake, time.Hour, func(s *lambda.Settings) {
		s.DockerFlags = "-e FOO=flag --ulimit nofile=1024:1024 --ulimit core=10737418240 " +
			"--add-host db:10.0.0.8 --add-host cache:10.0.0.7 --add-host db:10.0.0.9 -l team=a --privileged " +
			"-u 1000 --dns 10.0.0.2 -v /host:/ctr:ro -p 8080:80/udp --network flagnet"
		s.DockerNetwork = "gostacknet"
		s.InitUser = new("root")
		s.MaxPayloadSize = 7*1024*1024 + 100
	})

	c.create("fn", zipOf(t, "x"), obj{fieldEnvironment: obj{fieldVariables: obj{"FOO": "fn", "BAR": "fn"}}})
	c.active("fn")

	got := c.invoke("fn", `{}`)
	require.Equal(t, http.StatusOK, got.status, got.body)

	env := fake.envOf()
	assert.Equal(t, "flag", env["FOO"], "a flag's -e wins over the function's variable")
	assert.Equal(t, "fn", env["BAR"])
	assert.Equal(t, "root", env["LOCALSTACK_USER"])
	assert.Equal(t, "7340132", env["LOCALSTACK_MAX_PAYLOAD_SIZE"])

	spec := fake.specOf()
	assert.Equal(t, []container.Ulimit{
		{Name: "nofile", Soft: 1024, Hard: 1024}, {Name: "core", Soft: 10737418240, Hard: 10737418240},
	}, spec.Ulimits)
	assert.Equal(t, []string{
		"db:10.0.0.9", "cache:10.0.0.7", "localhost.localstack.cloud:127.0.0.1",
		"sync-localhost.localstack.cloud:127.0.0.1", "streaming-localhost.localstack.cloud:127.0.0.1",
	}, spec.ExtraHosts, "a later --add-host of a host replaces the earlier in its place")
	assert.Equal(t, "a", spec.Labels["team"])
	assert.Equal(t, "fn", spec.Labels["gostack.lambda.function"])
	assert.True(t, spec.Privileged)
	assert.Equal(t, "1000", spec.User)
	assert.Equal(t, []netip.Addr{netip.MustParseAddr("10.0.0.2")}, spec.DNS)
	assert.Equal(t, []string{"/host:/ctr"}, spec.Binds)
	assert.Equal(t, []container.PortBinding{{HostPort: "8080", ContainerPort: 80, Protocol: "udp"}}, spec.Ports)
	assert.Equal(t, "flagnet", spec.Network)
}

// TestInvokeLargeResult: with LAMBDA_LIMITS_MAX_FUNCTION_PAYLOAD_SIZE_BYTES
// over 16 MiB, a result larger than 16 MiB reaches the caller whole.
func TestInvokeLargeResult(t *testing.T) {
	const size = 17 << 20

	fake := newFakeEngine()
	fake.response = []byte(`"` + strings.Repeat("a", size-2) + `"`)

	_, c, _ := newInvokerTuned(t, fake, time.Hour, func(s *lambda.Settings) { s.MaxPayloadSize = 20 << 20 })

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	got := c.invoke("fn", `{}`)
	require.Equal(t, http.StatusOK, got.status)
	assert.Equal(t, size, len(got.body), "the whole result") //nolint:testifylint // Len would print 17 MiB
}

// TestInvokeNetwork: without a --network flag the container joins the first
// of LAMBDA_DOCKER_NETWORK.
func TestInvokeNetwork(t *testing.T) {
	fake := newFakeEngine()
	_, c, _ := newInvokerTuned(t, fake, time.Hour, func(s *lambda.Settings) { s.DockerNetwork = "gostacknet, other" })

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")
	require.Equal(t, http.StatusOK, c.invoke("fn", `{}`).status)

	assert.Equal(t, "gostacknet", fake.specOf().Network)
}

// TestInvokeEmptyInitUser: LAMBDA_INIT_USER set empty sets LOCALSTACK_USER
// empty, as LocalStack's `is not None` does.
func TestInvokeEmptyInitUser(t *testing.T) {
	fake := newFakeEngine()
	_, c, _ := newInvokerTuned(t, fake, time.Hour, func(s *lambda.Settings) { s.InitUser = new("") })

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")
	require.Equal(t, http.StatusOK, c.invoke("fn", `{}`).status)

	user, ok := fake.envOf()["LOCALSTACK_USER"]
	assert.True(t, ok, "LOCALSTACK_USER is set")
	assert.Empty(t, user)
}

// TestInvokeNoHostsLineForName: when gostack's address is a name, not an IP
// address, no localhost.localstack.cloud line is added.
func TestInvokeNoHostsLineForName(t *testing.T) {
	fake := newFakeEngine()
	_, c, _ := newInvokerTuned(t, fake, time.Hour, func(s *lambda.Settings) { s.HostnameFromLambda = "localhost" })

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	got := c.invoke("fn", `{}`)
	require.Equal(t, http.StatusOK, got.status, got.body)

	assert.Empty(t, fake.specOf().ExtraHosts)
}

// TestInvokeDefaultEnvironment: with no LAMBDA_INIT_USER the container has no
// LOCALSTACK_USER, and a zero payload limit sets no
// LOCALSTACK_MAX_PAYLOAD_SIZE.
func TestInvokeDefaultEnvironment(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")
	require.Equal(t, http.StatusOK, c.invoke("fn", `{}`).status)

	env := fake.envOf()
	assert.NotContains(t, env, "LOCALSTACK_USER")
	assert.NotContains(t, env, "LOCALSTACK_MAX_PAYLOAD_SIZE")
	assert.Empty(t, fake.specOf().Ulimits)
}

// TestInvokeBadDockerFlags: LAMBDA_DOCKER_FLAGS that do not parse fail the
// start, which Invoke answers as LocalStack's internal error.
func TestInvokeBadDockerFlags(t *testing.T) {
	fake := newFakeEngine()
	_, c, _ := newInvokerTuned(t, fake, time.Hour, func(s *lambda.Settings) { s.DockerFlags = "invalid_flags" })

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	got := c.invoke("fn", `{}`)
	require.Equal(t, http.StatusInternalServerError, got.status, got.body)

	var body struct {
		Type    string `json:"__type"`
		Message string `json:"message"`
	}

	require.NoError(t, json.Unmarshal([]byte(got.body), &body))
	assert.Contains(t, body.Type, "ServiceException")
	assert.Regexp(t, `^\[[^]]*\] Internal error while executing lambda fn:\$LATEST\. Caused by `, body.Message)
	assert.Zero(t, fake.createdCount(), "no container is made")
}

// TestInvokeArchitecture: a function runs on its architecture's platform,
// unless LAMBDA_IGNORE_ARCHITECTURE leaves the platform to the host, or a
// --platform flag names one.
func TestInvokeArchitecture(t *testing.T) {
	tests := []struct {
		name string
		tune func(*lambda.Settings)
		want container.Platform
	}{
		{name: "its architecture", want: container.Platform{OS: "linux", Arch: armArch}},
		{name: "ignored", tune: func(s *lambda.Settings) { s.IgnoreArchitecture = true }, want: container.Platform{}},
		{
			name: "a flag",
			tune: func(s *lambda.Settings) { s.IgnoreArchitecture, s.DockerFlags = true, "--platform linux/amd64" },
			want: container.Platform{OS: "linux", Arch: "amd64"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeEngine()
			_, c, _ := newInvokerTuned(t, fake, time.Hour, tt.tune)

			c.create("fn", zipOf(t, "x"), obj{fieldArchitectures: []string{armArch}})
			c.active("fn")
			require.Equal(t, http.StatusOK, c.invoke("fn", `{}`).status)

			assert.Equal(t, tt.want, fake.specOf().Platform)
		})
	}
}

// TestInvokeKeepsTraceHeader: the caller's X-Amzn-Trace-Id reaches the
// function with its Root and Parent and Sampled=1; a call without one gets a
// new root.
func TestInvokeKeepsTraceHeader(t *testing.T) {
	fake := newFakeEngine()
	_, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	got := c.invoke("fn", `{}`, "X-Amzn-Trace-Id",
		"Root=1-3152b799-8954dae64eda91bc9a23a7e8;Parent=7fa8c0f79203be72;Sampled=0;Self=1-x")
	require.Equal(t, http.StatusOK, got.status, got.body)
	require.Equal(t, http.StatusOK, c.invoke("fn", `{}`).status)

	traces := fake.tracesOf()
	require.Len(t, traces, 2)
	assert.Equal(t, "Root=1-3152b799-8954dae64eda91bc9a23a7e8;Parent=7fa8c0f79203be72;Sampled=1", traces[0])
	assert.Regexp(t, `^Root=1-[0-9a-f]{8}-[0-9a-f]{24};Parent=[0-9a-f]{16};Sampled=1$`, traces[1])
	assert.NotContains(t, traces[1], "3152b799")
}

// TestInvokeEventMakesEmptyParent: an Event invocation given an empty Parent
// runs with a new one, as LocalStack's queued header leaves the empty one
// out.
func TestInvokeEventMakesEmptyParent(t *testing.T) {
	fake := newFakeEngine()
	p, c := newInvoker(t, fake, time.Hour)

	c.create("fn", zipOf(t, "x"), nil)
	c.active("fn")

	got := c.invoke("fn", `{}`, "X-Amz-Invocation-Type", "Event", "X-Amzn-Trace-Id", "Root=1-a-b;Parent=")
	require.Equal(t, http.StatusAccepted, got.status, got.body)

	lambda.WaitWork(p)

	traces := fake.tracesOf()
	require.Len(t, traces, 1)
	assert.Regexp(t, `^Root=1-a-b;Parent=[0-9a-f]{16};Sampled=1$`, traces[0])
}
