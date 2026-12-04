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

			require.NoError(t, parseLambda(dynamoLookup(varLambdaKeepAliveMS, tt.give), &got))
			require.Equal(t, tt.want, got.Lambda.KeepAlive)
		})
	}
}
