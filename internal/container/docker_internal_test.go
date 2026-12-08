package container

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeDaemon answers the few Engine API calls Docker makes, at the API
// version it reports, with one image that is present or not.
type fakeDaemon struct {
	version string

	mu      sync.Mutex
	present bool
	// otherPlatform is an image of another platform under the tag: an
	// inspect finds it and a create for the platform does not, until a pull.
	otherPlatform bool
	requests      []string
	pulls         int
	// gate, when set, holds every pull until it is closed or the pull's
	// request ends.
	gate chan struct{}
	// pulling receives a value as each pull begins.
	pulling chan struct{}
}

// fnImage is the image the tests pull and create from.
const fnImage = "fn:1"

var versionPrefix = regexp.MustCompile(`^/v[0-9.]+`)

func (f *fakeDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := versionPrefix.ReplaceAllString(r.URL.Path, "")

	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+path+"?"+r.URL.RawQuery)
	present, other, gate := f.present, f.otherPlatform, f.gate
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")

	switch {
	case path == "/_ping":
		w.Header().Set("Api-Version", f.version)
		_, _ = w.Write([]byte("OK"))
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json"):
		if !present && !other {
			http.Error(w, `{"message":"No such image"}`, http.StatusNotFound)

			return
		}

		_, _ = w.Write([]byte(`{"Id":"sha256:1"}`))
	case r.Method == http.MethodPost && path == "/images/create":
		f.pull(w, r, gate)
	case r.Method == http.MethodPost && path == "/containers/create":
		if !present {
			http.Error(w, `{"message":"No such image: fn:1"}`, http.StatusNotFound)

			return
		}

		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"c1"}`))
	default:
		http.Error(w, `{"message":"page not found"}`, http.StatusNotFound)
	}
}

func (f *fakeDaemon) pull(w http.ResponseWriter, r *http.Request, gate chan struct{}) {
	f.mu.Lock()
	f.pulls++
	f.mu.Unlock()

	if f.pulling != nil {
		f.pulling <- struct{}{}
	}

	if gate != nil {
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}

	f.mu.Lock()
	f.present = true
	f.mu.Unlock()

	_, _ = w.Write([]byte(`{"status":"Downloaded newer image"}` + "\n"))
}

// queries are the query strings of the requests to path, in order.
func (f *fakeDaemon) queries(method, path string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []string

	for _, req := range f.requests {
		if p, q, _ := strings.Cut(req, "?"); p == method+" "+path {
			out = append(out, q)
		}
	}

	return out
}

func (f *fakeDaemon) setPresent(present bool) {
	f.mu.Lock()
	f.present = present
	f.mu.Unlock()
}

func (f *fakeDaemon) pullCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.pulls
}

// connectTo is a Docker client of f.
func connectTo(t *testing.T, f *fakeDaemon) *Docker {
	t.Helper()

	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	d, err := dial(t.Context(), client.WithHost("tcp://"+srv.Listener.Addr().String()))
	require.NoError(t, err)
	t.Cleanup(d.Close)

	return d
}

var arm = Platform{OS: "linux", Arch: "arm64"}

// oldAPI is an Engine API version below the one image inspect takes a
// platform at.
const oldAPI = "1.44"

// Test_EnsureImage_platformByAPIVersion: below API 1.49 the image inspect
// carries no platform, which the client refuses there, and the pull still
// does; from 1.49 both do.
func Test_EnsureImage_platformByAPIVersion(t *testing.T) {
	for _, tt := range []struct {
		version         string
		inspectPlatform bool
	}{
		{version: oldAPI, inspectPlatform: false},
		{version: "1.48", inspectPlatform: false},
		{version: "1.49", inspectPlatform: true},
	} {
		t.Run(tt.version, func(t *testing.T) {
			f := &fakeDaemon{version: tt.version}
			d := connectTo(t, f)

			require.NoError(t, d.EnsureImage(t.Context(), fnImage, arm))

			inspects := f.queries(http.MethodGet, "/images/fn:1/json")
			require.Len(t, inspects, 1)
			assert.Equal(t, tt.inspectPlatform, strings.Contains(inspects[0], "platform="), inspects[0])

			pulls := f.queries(http.MethodPost, "/images/create")
			require.Len(t, pulls, 1)
			assert.Contains(t, pulls[0], "platform=linux%2Farm64")
		})
	}
}

// Test_EnsureImage_partialPlatform: a platform without both an OS and an
// architecture is inspected without it, which the daemon's inspect refuses,
// and still pulled with it.
func Test_EnsureImage_partialPlatform(t *testing.T) {
	f := &fakeDaemon{version: "1.49"}
	d := connectTo(t, f)

	require.NoError(t, d.EnsureImage(t.Context(), fnImage, Platform{OS: "linux"}))

	inspects := f.queries(http.MethodGet, "/images/fn:1/json")
	require.Len(t, inspects, 1)
	assert.NotContains(t, inspects[0], "platform=")

	pulls := f.queries(http.MethodPost, "/images/create")
	require.Len(t, pulls, 1)
	assert.Contains(t, pulls[0], "platform=linux")
}

// Test_Create_imageRemovedAfterPull: an image removed after its pull was
// cached (docker rmi) is pulled again and the create tried once more.
func Test_Create_imageRemovedAfterPull(t *testing.T) {
	f := &fakeDaemon{version: oldAPI, present: true}
	d := connectTo(t, f)

	require.NoError(t, d.EnsureImage(t.Context(), fnImage, arm))
	assert.Zero(t, f.pullCount(), "a present image is not pulled")

	f.setPresent(false)

	id, err := d.Create(t.Context(), Spec{Name: "c", Image: fnImage, Platform: arm})
	require.NoError(t, err)
	assert.Equal(t, "c1", id)
	assert.Equal(t, 1, f.pullCount())
	assert.Len(t, f.queries(http.MethodPost, "/containers/create"), 2)
}

// Test_ImageConfig_imageRemovedAfterPull: an image removed after its pull
// was cached is ErrNoImage to the inspect, EnsureImage still answers from
// its cache, and Repull brings it back.
func Test_ImageConfig_imageRemovedAfterPull(t *testing.T) {
	f := &fakeDaemon{version: oldAPI}
	d := connectTo(t, f)

	require.NoError(t, d.EnsureImage(t.Context(), fnImage, arm))
	require.Equal(t, 1, f.pullCount())

	f.setPresent(false)

	_, err := d.ImageConfig(t.Context(), fnImage)
	require.ErrorIs(t, err, ErrNoImage)

	require.NoError(t, d.EnsureImage(t.Context(), fnImage, arm))
	assert.Equal(t, 1, f.pullCount(), "EnsureImage remembers the pull")

	require.NoError(t, d.Repull(t.Context(), fnImage, arm))
	assert.Equal(t, 2, f.pullCount())

	_, err = d.ImageConfig(t.Context(), fnImage)
	require.NoError(t, err)
}

// Test_Create_otherPlatformBelowAPI149: below API 1.49 an inspect cannot ask
// for a platform, so another platform's image under the tag counts as
// present; the create that then finds no image for the function's platform
// pulls without the inspect and creates once more.
func Test_Create_otherPlatformBelowAPI149(t *testing.T) {
	f := &fakeDaemon{version: oldAPI, otherPlatform: true}
	d := connectTo(t, f)

	require.NoError(t, d.EnsureImage(t.Context(), fnImage, arm))
	assert.Zero(t, f.pullCount(), "the other platform's image passes the inspect")

	id, err := d.Create(t.Context(), Spec{Name: "c", Image: fnImage, Platform: arm})
	require.NoError(t, err)
	assert.Equal(t, "c1", id)
	assert.Equal(t, 1, f.pullCount(), "the retry pulls whatever the inspect says")
	assert.Len(t, f.queries(http.MethodPost, "/containers/create"), 2)
}

// Test_Create_replacesUnforcedPull: the retry of a create that found no image
// does not join a pull that inspects first, put in flight by another cold
// start; it starts its own pull without the inspect.
func Test_Create_replacesUnforcedPull(t *testing.T) {
	f := &fakeDaemon{version: oldAPI, otherPlatform: true}
	d := connectTo(t, f)

	key := pullKey(fnImage, arm)
	d.mu.Lock()
	d.pulls[key] = &pull{done: make(chan struct{})}
	d.mu.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	id, err := d.Create(ctx, Spec{Name: "c", Image: fnImage, Platform: arm})
	require.NoError(t, err, "joining the planted pull waits until ctx ends")
	assert.Equal(t, "c1", id)
	assert.Equal(t, 1, f.pullCount())
}

// Test_Create_imageStillMissing: a create that still finds no image after
// the pull answers the error, after one retry.
func Test_Create_imageStillMissing(t *testing.T) {
	f := &fakeDaemon{version: oldAPI}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/containers/create") {
			f.mu.Lock()
			f.requests = append(f.requests, r.Method+" /containers/create?")
			f.mu.Unlock()
			http.Error(w, `{"message":"No such image: fn:1"}`, http.StatusNotFound)

			return
		}

		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	d, err := dial(t.Context(), client.WithHost("tcp://"+srv.Listener.Addr().String()))
	require.NoError(t, err)
	t.Cleanup(d.Close)

	_, err = d.Create(t.Context(), Spec{Name: "c", Image: fnImage, Platform: arm})
	require.Error(t, err)
	assert.Len(t, f.queries(http.MethodPost, "/containers/create"), 2)
}

// Test_EnsureImage_firstCallerGoesAway: the caller that started a shared
// pull going away ends its own wait only; the others get the pull's outcome.
func Test_EnsureImage_firstCallerGoesAway(t *testing.T) {
	f := &fakeDaemon{version: oldAPI, gate: make(chan struct{}), pulling: make(chan struct{}, 1)}
	d := connectTo(t, f)

	first, cancel := context.WithCancel(t.Context())
	firstDone := make(chan error, 1)

	go func() { firstDone <- d.EnsureImage(first, fnImage, arm) }()

	<-f.pulling

	secondDone := make(chan error, 1)

	go func() { secondDone <- d.EnsureImage(t.Context(), fnImage, arm) }()

	cancel()
	require.ErrorIs(t, <-firstDone, context.Canceled)

	close(f.gate)

	select {
	case err := <-secondDone:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the second caller still waits")
	}

	assert.Equal(t, 1, f.pullCount(), "one pull for both callers")
}

// Test_Close_endsPull: Close ends a pull in flight and waits for it; a
// waiter gets an error and a later call is refused.
func Test_Close_endsPull(t *testing.T) {
	f := &fakeDaemon{version: oldAPI, gate: make(chan struct{}), pulling: make(chan struct{}, 1)}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	d, err := dial(t.Context(), client.WithHost("tcp://"+srv.Listener.Addr().String()))
	require.NoError(t, err)

	done := make(chan error, 1)

	go func() { done <- d.EnsureImage(t.Context(), fnImage, arm) }()

	<-f.pulling
	d.Close()

	require.Error(t, <-done)
	require.ErrorIs(t, d.EnsureImage(t.Context(), fnImage, arm), errClosed)
}
