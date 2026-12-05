package lambda_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/container"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// armArch is Lambda's and Docker's name of the ARM architecture.
const armArch = "arm64"

// TestInvokeDockerFlags:LAMBDA_DOCKER_FLAGS reaches the container, its -e
// over the function's own variables; LAMBDA_INIT_USER and
// LAMBDA_LIMITS_MAX_FUNCTION_PAYLOAD_SIZE_BYTES reach lambda-runtime-init;
// localhost.localstack.cloud names gostack.
func TestInvokeDockerFlags(t *testing.T) {
	fake := newFakeEngine()
	_, c, _ := newInvokerTuned(t, fake, time.Hour, func(s *lambda.Settings) {
		s.DockerFlags = "-e FOO=flag --ulimit nofile=1024:1024 --ulimit core=10737418240 " +
			"--add-host db:10.0.0.9 -l team=a --privileged"
		s.InitUser = "root"
		s.MaxPayloadSize = 7*1024*1024 + 100
	})

	c.create("fn", zipOf(t, "x"), obj{"Environment": obj{"Variables": obj{"FOO": "fn", "BAR": "fn"}}})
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
	assert.Equal(t, []string{"db:10.0.0.9", "localhost.localstack.cloud:127.0.0.1"}, spec.ExtraHosts)
	assert.Equal(t, "a", spec.Labels["team"])
	assert.Equal(t, "fn", spec.Labels["gostack.lambda.function"])
	assert.True(t, spec.Privileged)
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

			c.create("fn", zipOf(t, "x"), obj{"Architectures": []string{armArch}})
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
