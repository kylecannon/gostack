package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/config"
	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_setRequestLimits_raisedBody: with the default settings and the real
// providers, start-up raises Lambda's zip calls to 70,167,211 bytes with a
// raised bound of two bodies at it, and leaves the in-flight bound at 64 MiB,
// so a dense decode has the room it has with nothing raised: 323 MiB under a
// 512 MiB container and 105 MiB under 256 MiB. A 20 MiB body to any other
// operation, Lambda's own included, still answers 413 naming
// GOSTACK_MAX_REQUEST_BODY.
func Test_setRequestLimits_raisedBody(t *testing.T) {
	cfg, err := config.Load()
	require.NoError(t, err)

	services := newProviders(cfg, func(string) {})

	setRequestLimits(cfg.Settings(), services.regs)
	t.Cleanup(func() {
		protocol.SetInFlight(0)
		protocol.SetRaisedBody(0)
		protocol.SetMaxBody(protocol.DefaultMaxBody)
		protocol.SetBodyIdle(protocol.DefaultBodyIdle)
	})

	const lambdaRequest = 70_167_211

	assert.Equal(t, protocol.DefaultMaxBody, protocol.MaxBody())
	assert.Equal(t, int64(lambdaRequest), protocol.RaisedBody())

	bound, _ := protocol.InFlight()
	assert.Equal(t, protocol.DefaultInFlight, bound)

	raised, _ := protocol.RaisedInFlight()
	assert.Equal(t, int64(2*(lambdaRequest+1)), raised)

	for _, memory := range []int64{512 << 20, 256 << 20} {
		old := protocol.SetMemoryCap(protocol.SoftLimit(memory))
		room := protocol.SoftLimit(memory) - (64 << 20) - protocol.HeapSlack

		require.NoError(t, protocol.CheckHeapRoom(room), "memory %d", memory)
		require.ErrorIs(t, protocol.CheckHeapRoom(room+1), protocol.ErrNoHeapRoom, "memory %d", memory)
		protocol.SetMemoryCap(old)
	}

	gw, err := gateway.New(settingsFunc(cfg), services.regs, nil, nil)
	require.NoError(t, err)

	services.bind(gw.Handler())

	server := httptest.NewServer(gw.Handler())
	t.Cleanup(server.Close)

	const kmsAuth = "AWS4-HMAC-SHA256 Credential=test/20250101/us-east-1/kms/aws4_request, " +
		"SignedHeaders=host, Signature=x"
	const lambdaAuth = "AWS4-HMAC-SHA256 Credential=test/20250101/us-east-1/lambda/aws4_request, " +
		"SignedHeaders=host, Signature=x"

	big := strings.Repeat("a", 20<<20)

	answer := send(t, server, http.MethodPost, "/", map[string]string{
		headerAuthorization: kmsAuth, headerContentType: "application/x-amz-json-1.1",
		headerTarget: "TrentService.ListKeys",
	}, `{"Marker":"`+big+`"}`, http.StatusRequestEntityTooLarge)
	assert.Contains(t, answer, "GOSTACK_MAX_REQUEST_BODY")

	answer = send(t, server, http.MethodPut, "/2015-03-31/functions/fn/configuration", map[string]string{
		headerAuthorization: lambdaAuth, headerContentType: "application/json",
	}, `{"Description":"`+big+`"}`, http.StatusRequestEntityTooLarge)
	assert.Contains(t, answer, "GOSTACK_MAX_REQUEST_BODY")

	assert.Zero(t, held())
}
