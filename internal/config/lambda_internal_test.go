package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Test_parseLambda_keepAlive: only an unset LAMBDA_KEEPALIVE_MS takes the
// 600 s default; 0 stays 0, which removes a container right after each
// invocation, as LocalStack's Timer(0) does.
func Test_parseLambda_keepAlive(t *testing.T) {
	tests := []struct {
		name string
		give string
		want time.Duration
	}{
		{name: "unset is the default", give: "", want: 600 * time.Second},
		{name: "zero stays zero", give: "0", want: 0},
		{name: "a number of milliseconds", give: "1500", want: 1500 * time.Millisecond},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got Settings

			require.NoError(t, parseLambda(dynamoLookup(varLambdaKeepAliveMS, tt.give), unset, &got))
			require.Equal(t, tt.want, got.Lambda.KeepAlive)
		})
	}
}

// Test_lambdaSettingsSet: the LAMBDA_* settings the lambda_ tests patch
// through POST /_localstack/config reach the settings, as the test sends
// them: a string, a bool and a number.
func Test_lambdaSettingsSet(t *testing.T) {
	cfg := mustLoad(t)

	l := cfg.Settings().Lambda
	require.Empty(t, l.DockerFlags)
	require.False(t, l.IgnoreArchitecture)
	require.Nil(t, l.InitUser)
	require.Equal(t, int64(6*1024*1024+100), l.MaxPayloadSize)

	require.NoError(t, cfg.Set(varLambdaDockerFlags, "--ulimit nofile=1024:1024"))
	require.NoError(t, cfg.Set(varLambdaIgnoreArchitecture, true))
	require.NoError(t, cfg.Set(varLambdaInitUser, "root"))
	require.NoError(t, cfg.Set(varLambdaMaxPayloadSize, "7340132"))
	require.NoError(t, cfg.Set(varLambdaRuntimeEnvTimeout, 2))

	l = cfg.Settings().Lambda
	require.Equal(t, "--ulimit nofile=1024:1024", l.DockerFlags)
	require.True(t, l.IgnoreArchitecture)
	require.Equal(t, new("root"), l.InitUser)
	require.Equal(t, int64(7340132), l.MaxPayloadSize)
	require.Equal(t, 2*time.Second, l.StartupTimeout)

	require.Error(t, cfg.Set(varLambdaMaxPayloadSize, "big"), "a number Python's int() refuses")
}

// unset is an isSet of no variable.
func unset(string) bool { return false }

// Test_lambdaInitUserEmpty: LAMBDA_INIT_USER set empty, in the environment or
// by an update, is an empty user, not an unset one, as LocalStack's
// os.environ.get and `is not None` read it; unset, the endpoint reports null.
func Test_lambdaInitUserEmpty(t *testing.T) {
	isolate(t)

	cfg := mustLoad(t)
	require.Nil(t, cfg.Settings().Lambda.InitUser)
	require.Nil(t, cfg.Value(varLambdaInitUser))

	require.NoError(t, cfg.Set(varLambdaInitUser, ""))
	require.Equal(t, new(""), cfg.Settings().Lambda.InitUser)
	require.IsType(t, "", cfg.Value(varLambdaInitUser), "an empty string, not null")
	require.Empty(t, cfg.Value(varLambdaInitUser))

	t.Setenv(varLambdaInitUser, "")
	require.Equal(t, new(""), mustLoad(t).Settings().Lambda.InitUser)

	t.Setenv("GOSTACK_"+varLambdaInitUser, "")
	t.Setenv(varLambdaInitUser, "sbx_user1051")
	require.Equal(t, new("sbx_user1051"), mustLoad(t).Settings().Lambda.InitUser,
		"an empty GOSTACK_ form falls through to the next, as viper reads it")
}
