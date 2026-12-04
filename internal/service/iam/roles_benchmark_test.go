package iam_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service/iam"
	"github.com/stretchr/testify/require"
)

// The role benchmark matrix (docs/standards.md, "Benchmarks"): CreateRole and
// GetRole through the real gateway handler, with no network between, and the
// snapshot and restore of the same roles. IAM speaks the query protocol only,
// so there is no protocol axis. Sub-benchmark names carry the axes, for example
//
//	BenchmarkGetRole/roles=1000/concurrency=16
//
// At concurrency 16 one iteration is 16 simultaneous calls, so ns/op is per
// sixteen calls. GetRole never marks IAM dirty, so it carries no persistence
// axis; CreateRole's persist=on rows count the MarkDirty a write adds.

const benchEndpoint = "http://localhost:4566/"

var (
	benchConcurrency = []int{1, 16, 64}
	// benchRoleCounts is the count ladder of the roles an account holds.
	benchRoleCounts = []int{10, 1_000}
	// benchDocuments are a small trust policy and one of 2 KiB, the default
	// quota of a role's trust policy.
	benchDocuments = []struct {
		name string
		size int
	}{{"small", 0}, {"2KiB", 2 << 10}}
	// benchTagCounts are a role with no tags and one with ten, which runs the
	// tag checks.
	benchTagCounts = []int{0, 10}
	benchAuth      = "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/iam/aws4_request, " +
		"SignedHeaders=host, Signature=x"
)

// sink is a ResponseWriter that keeps the status and drops the body.
type sink struct {
	header http.Header
	status int
}

func newSink() *sink { return &sink{header: http.Header{}, status: http.StatusOK} }

func (s *sink) Header() http.Header { return s.header }

func (s *sink) WriteHeader(status int) { s.status = status }

func (*sink) Write(p []byte) (int, error) { return len(p), nil }

// send serves one query call of action and fails on any answer but 200.
func send(h http.Handler, w *sink, action string, body string) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, benchEndpoint,
		strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("build %s: %w", action, err)
	}

	req.Header = http.Header{
		"Authorization": {benchAuth},
		"Content-Type":  {"application/x-www-form-urlencoded; charset=utf-8"},
	}
	w.status = http.StatusOK
	clear(w.header)
	h.ServeHTTP(w, req)

	if w.status != http.StatusOK {
		return fmt.Errorf("%s answered %d", action, w.status)
	}

	return nil
}

// form is the body of a query call of action with params.
func form(action string, params url.Values) string {
	params.Set(actionParam, action)
	params.Set("Version", "2010-05-08")

	return params.Encode()
}

// benchTrustPolicy is a trust policy of at least size bytes, padded in a
// statement ID.
func benchTrustPolicy(size int) string {
	const head = `{"Version":"2012-10-17","Statement":[{"Sid":"`

	const tail = `","Effect":"Allow","Principal":{"Service":"lambda.amazonaws.com"},"Action":"sts:AssumeRole"}]}`

	return head + strings.Repeat("s", max(0, size-len(head)-len(tail))) + tail
}

// roleName is the name of the role numbered i.
func roleName(i int) string { return "role-" + strconv.Itoa(i) }

// filledRoles returns a provider whose default account holds n roles, and
// the handler in front of it.
func filledRoles(b *testing.B, n int) (*iam.Provider, http.Handler) {
	b.Helper()

	p := iam.New(nil)
	h := handlerFor(b, p, nil)
	w := newSink()

	for i := range n {
		body := form("CreateRole", url.Values{roleParam: {roleName(i)}, trustParam: {trustPolicy}})
		require.NoError(b, send(h, w, "CreateRole", body))
	}

	return p, h
}

// fanOut runs fn once on each of workers goroutines and returns the first error.
func fanOut(workers int, fn func(worker int) error) error {
	errs := make([]error, workers)

	var wg sync.WaitGroup

	for worker := range workers {
		wg.Go(func() { errs[worker] = fn(worker) })
	}

	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	return nil
}

func BenchmarkGetRole(b *testing.B) {
	for _, n := range benchRoleCounts {
		for _, workers := range benchConcurrency {
			b.Run(fmt.Sprintf("roles=%d/concurrency=%d", n, workers), func(b *testing.B) {
				_, h := filledRoles(b, n)

				bodies := make([]string, workers)
				sinks := make([]*sink, workers)

				for worker := range workers {
					bodies[worker] = form("GetRole", url.Values{roleParam: {roleName(worker * (n / 64) % n)}})
					sinks[worker] = newSink()
				}

				b.ReportAllocs()

				for b.Loop() {
					err := fanOut(workers, func(worker int) error {
						return send(h, sinks[worker], "GetRole", bodies[worker])
					})
					require.NoError(b, err)
				}
			})
		}
	}
}

// BenchmarkCreateRole creates a new role on every call, across the trust
// policy size and the tag count, with persistence off and then on.
func BenchmarkCreateRole(b *testing.B) {
	for _, persisted := range []bool{false, true} {
		for _, document := range benchDocuments {
			for _, tags := range benchTagCounts {
				for _, workers := range benchConcurrency {
					name := fmt.Sprintf("document=%s/tags=%d/concurrency=%d", document.name, tags, workers)
					if persisted {
						name = "persist=on/" + name
					}

					b.Run(name, func(b *testing.B) {
						p := iam.New(nil)

						var eng gateway.Dirtier
						if persisted {
							eng = benchEngine(b, p)
						}

						createRoles(b, handlerFor(b, p, eng), benchTrustPolicy(document.size), tags, workers)
					})
				}
			}
		}
	}
}

// benchEngine is a real engine for p whose save is an hour away, so a
// persisted row measures what a write adds by marking IAM dirty, not the save.
func benchEngine(b *testing.B, p *iam.Provider) *persist.Engine {
	b.Helper()

	engine := persist.New(persist.Config{
		PersistVarSet: true, BaseDir: b.TempDir(), Frequency: time.Hour,
		MountDetector: func(string) bool { return false },
	})
	engine.Register(iamName, p.Registration().Persist)
	b.Cleanup(func() { require.NoError(b, engine.Close(context.Background())) })

	return engine
}

// createRoles is one cell of BenchmarkCreateRole, through h.
func createRoles(b *testing.B, h http.Handler, document string, tags, workers int) {
	b.Helper()

	params := url.Values{trustParam: {document}}

	for i := range tags {
		member := "Tags.member." + strconv.Itoa(i+1)
		params.Set(member+".Key", "key-"+strconv.Itoa(i))
		params.Set(member+".Value", "value-"+strconv.Itoa(i))
	}

	// Every body is the same but for the role name, which comes last: each
	// call names a role no call has named before.
	prefix := form("CreateRole", params) + "&" + roleParam + "="

	var next atomic.Int64

	sinks := make([]*sink, workers)
	for worker := range workers {
		sinks[worker] = newSink()
	}

	b.SetBytes(int64(len(document) * workers))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(workers, func(worker int) error {
			return send(h, sinks[worker], "CreateRole", prefix+roleName(int(next.Add(1))))
		})
		require.NoError(b, err)
	}
}

// countingWriter counts the bytes written to it.
type countingWriter struct{ n int }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.n += len(p)

	return len(p), nil
}

// benchFills are the kinds of state a snapshot holds, each filled n deep:
// roles, users with two access keys each, and managed policies.
var benchFills = []struct {
	name string
	fill func(b *testing.B, n int) *iam.Provider
}{
	{"roles", func(b *testing.B, n int) *iam.Provider { p, _ := filledRoles(b, n); return p }},
	{"users", filledUsers},
	{"policies", filledPolicies},
}

// filledUsers returns a provider whose default account holds n users with two
// access keys each.
func filledUsers(b *testing.B, n int) *iam.Provider {
	b.Helper()

	p := iam.New(nil)
	h := handlerFor(b, p, nil)
	w := newSink()

	for i := range n {
		user := url.Values{userParam: {"user-" + strconv.Itoa(i)}}
		require.NoError(b, send(h, w, "CreateUser", form("CreateUser", user)))
		require.NoError(b, send(h, w, "CreateAccessKey", form("CreateAccessKey", user)))
		require.NoError(b, send(h, w, "CreateAccessKey", form("CreateAccessKey", user)))
	}

	return p
}

// filledPolicies returns a provider whose default account holds n managed
// policies.
func filledPolicies(b *testing.B, n int) *iam.Provider {
	b.Helper()

	p := iam.New(nil)
	h := handlerFor(b, p, nil)
	w := newSink()

	for i := range n {
		body := form("CreatePolicy", url.Values{policyParam: {"policy-" + strconv.Itoa(i)}, docParam: {permissions}})
		require.NoError(b, send(h, w, "CreatePolicy", body))
	}

	return p
}

func BenchmarkSnapshot(b *testing.B) {
	for _, fill := range benchFills {
		for _, n := range benchRoleCounts {
			b.Run(fill.name+"="+strconv.Itoa(n), func(b *testing.B) {
				benchSnapshot(b, fill.fill(b, n))
			})
		}
	}
}

func benchSnapshot(b *testing.B, p *iam.Provider) {
	b.Helper()

	var file countingWriter

	b.ReportAllocs()

	for b.Loop() {
		file.n = 0
		require.NoError(b, p.Snapshot(&file))
	}

	b.SetBytes(int64(file.n))
}

func BenchmarkRestore(b *testing.B) {
	for _, fill := range benchFills {
		for _, n := range benchRoleCounts {
			b.Run(fill.name+"="+strconv.Itoa(n), func(b *testing.B) {
				benchRestore(b, fill.fill(b, n))
			})
		}
	}
}

func benchRestore(b *testing.B, p *iam.Provider) {
	b.Helper()

	var file bytes.Buffer
	require.NoError(b, p.Snapshot(&file))

	raw := file.Bytes()
	target := iam.New(nil)

	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()

	for b.Loop() {
		require.NoError(b, target.Restore(bytes.NewReader(raw)))
	}
}
