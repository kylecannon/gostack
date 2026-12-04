package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/ses"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sesServer is gostack's SES behind its gateway, in this process, with the
// mailbox at /_aws/ses as the image serves it.
func sesServer(t *testing.T) client {
	t.Helper()

	services := []service.Registration{ses.New().Registration()}

	g, err := gateway.New(
		func() gateway.Settings { return gateway.Settings{Listen: []string{listenAll}} }, services, nil, nil,
	)
	require.NoError(t, err)

	srv := httptest.NewServer(g.Handler())
	t.Cleanup(srv.Close)

	return client{endpoint: srv.URL}
}

func Test_ses_workload_runs_against_the_service(t *testing.T) {
	c := sesServer(t)

	for _, cell := range cellsFor(profileFull, target{}, serviceSES) {
		t.Run(cell.id(), func(t *testing.T) {
			wl, err := findWorkload(cell.Service, cell.Workload)
			require.NoError(t, err)

			run, err := wl.Run(t.Context(), c, cell, 50*time.Millisecond)
			require.NoError(t, err)
			assert.Positive(t, run.Cycles)

			for _, op := range wl.Ops() {
				stats := run.Ops[op]
				assertTimed(t, run, cell, stats, op)
				assert.Zero(t, stats.Errors, "%s: %s failed", cell.id(), op)
			}
		})
	}

	// Every cycle removed what it sent, so the mailbox is empty.
	resp, err := http.Get(c.endpoint + sesMailbox) //nolint:noctx // a test's one read
	require.NoError(t, err)

	defer func() { _ = resp.Body.Close() }()

	var body [64]byte
	n, _ := resp.Body.Read(body[:])
	assert.JSONEq(t, `{"messages":[]}`, string(body[:n]))
}

func Test_ses_workload_refuses_cells_it_cannot_run(t *testing.T) {
	c := sesServer(t)

	for _, cell := range []cellSpec{
		sesCell(sesPayloadLimit+1, "", levelLow),
		sesCell(0, "", levelLow),
		sesCell(sesPayloadSmall, "", 0),
	} {
		_, err := sesSendWorkload{}.Run(t.Context(), c, cell, time.Millisecond)
		require.ErrorIs(t, err, errBadAxis, cell.id())
	}
}

func Test_ses_cells(t *testing.T) {
	// 2 payloads x 3 concurrencies, persistence off and on.
	assert.Len(t, cellsFor(profileFull, target{persistable: true}, serviceSES), 2*6)
	assert.Len(t, cellsFor(profileFull, target{}, serviceSES), 6, "a target that does not persist")
	assert.Len(t, cellsFor(profileQuick, target{persistable: true}, serviceSES), 3)
	assert.Len(t, cellsFor(profileQuick, target{}, serviceSES), 2, "a target that does not persist")

	ids := map[string]bool{}
	for _, c := range cellsFor(profileFull, target{persistable: true}, serviceSES) {
		assert.False(t, ids[c.id()], "%s is listed twice", c.id())

		ids[c.id()] = true
	}

	for _, c := range cellsFor(profileQuick, target{persistable: true}, serviceSES) {
		assert.True(t, ids[c.id()], "%s is not a cell of the full profile", c.id())
	}

	assert.Equal(t, "ses/send/persist=off/payload=256B/c=16", sesCell(sesPayloadSmall, "", levelMid).id())
	assert.Equal(t, "ses/send/persist=on/payload=64KiB/c=64", sesCell(sesPayloadMedium, persistEnvSES, levelHigh).id())
}
