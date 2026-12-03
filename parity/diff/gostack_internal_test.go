package main

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gostackServices is what a service needs served in process: its
// registrations, with any service it calls (SNS delivers to SQS), and the
// routes it mounts on the gateway's internal router. A registration two
// services both list is served once.
type gostackServices struct {
	regs     []service.Registration
	internal func(chi.Router)
}

// gostacks holds, by service name, what builds each registered service's
// in-process gostack. It lives in the tests, so the harness binary, which
// only talks to images and endpoints, imports no gostack package.
var gostacks = map[string]func() gostackServices{}

// serveGostack registers the in-process gostack of the service name. Each
// <svc>_internal_test.go calls it from a package-level declaration, as
// <svc>.go calls register.
//
//nolint:unparam // the result is what lets a package-level declaration call it
func serveGostack(name string, build func() gostackServices) bool {
	if _, ok := gostacks[name]; ok {
		panic("parity-diff: in-process gostack " + name + " registered twice")
	}

	gostacks[name] = build

	return true
}

// newServer serves an in-process gostack with every registered service on a
// loopback port, wired as cmd/gostack's start wires them: each service's
// internal routes (SNS's signing certificate) are mounted, and the services
// call each other through an in-process hub on the gateway's internal handler,
// so SNS delivers to SQS. wrap, when set, sits between the client and the
// gateway; the services' own calls do not pass through it.
func newServer(t *testing.T, wrap func(http.Handler) http.Handler) string {
	t.Helper()

	return serve(t, wrap, func(gw *gateway.Gateway) http.Handler { return inproc.NewHub(gw.InternalHandler()) })
}

// serve is newServer with the handler each service is bound to and calls the
// others through: an in-process hub on the gateway's internal handler, as
// start binds them, or another, to prove a case sees a server wired
// otherwise.
func serve(t *testing.T, wrap func(http.Handler) http.Handler, bind func(*gateway.Gateway) http.Handler) string {
	t.Helper()

	var (
		regs     []service.Registration
		internal []func(chi.Router)
	)

	for _, name := range slices.Sorted(maps.Keys(gostacks)) {
		g := gostacks[name]()

		for _, r := range g.regs {
			if !slices.ContainsFunc(regs, func(have service.Registration) bool {
				return have.Metadata.Name == r.Metadata.Name
			}) {
				regs = append(regs, r)
			}
		}

		if g.internal != nil {
			internal = append(internal, g.internal)
		}
	}

	for _, r := range regs {
		if r.Close != nil {
			t.Cleanup(func() { r.Close(context.WithoutCancel(t.Context())) })
		}
	}

	gw, err := gateway.New(
		func() gateway.Settings { return gateway.Settings{Listen: []string{"0.0.0.0:4566"}} },
		regs, func(r chi.Router) {
			for _, mount := range internal {
				mount(r)
			}
		}, nil,
	)
	require.NoError(t, err)

	bound := bind(gw)
	for _, r := range regs {
		if r.Bind != nil {
			r.Bind(bound)
		}
	}

	h := gw.Handler()
	if wrap != nil {
		h = wrap(h)
	}

	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	return srv.URL
}

// Test_gostacks checks that every service with a corpus has an in-process
// gostack, and that none is registered for a service the harness lacks.
func Test_gostacks(t *testing.T) {
	for _, name := range registered() {
		assert.Contains(t, gostacks, name, "%s has a corpus and no in-process gostack", name)
	}

	for name := range gostacks {
		assert.Contains(t, services, name, "an in-process gostack for %s, which the harness does not register", name)
	}
}
