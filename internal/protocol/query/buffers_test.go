package query_test

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/kylecannon/gostack/internal/protocol/query"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// receiveEnvelope is the envelope of the responses these tests write.
func receiveEnvelope() *query.Envelope {
	return &query.Envelope{Action: "Receive", Result: "ReceiveResult", RequestID: "r"}
}

// respond writes a response of one Body element per body through
// WriteResponse, the pooled path, and returns what was sent.
func respond(t testing.TB, bodies ...string) string {
	t.Helper()

	rec := httptest.NewRecorder()
	env := receiveEnvelope()
	query.WriteResponse(rec, env, func(w *query.Writer) {
		for _, body := range bodies {
			w.String("Body", body)
		}
	})

	return rec.Body.String()
}

// want is what respond sends for bodies that need no escaping.
func want(bodies ...string) string {
	var b strings.Builder

	b.WriteString("<?xml version='1.0' encoding='utf-8'?>\n<ReceiveResponse><ReceiveResult>")

	for _, body := range bodies {
		b.WriteString("<Body>" + body + "</Body>")
	}

	b.WriteString("</ReceiveResult><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></ReceiveResponse>")

	return b.String()
}

// A large buffer given back to largeBuffers is taken again by a later
// response, so no response may carry bytes of an earlier one. Each round
// writes a batch of large bodies marked Z, then a shorter large response and a
// small one, which take the buffers it returned, and checks that neither holds
// a Z. The rounds repeat because a collection between two responses can drop
// what largeBuffers holds, and a parallel test can take it.
func Test_WriteResponse_reusedBufferCarriesNoEarlierBytes(t *testing.T) {
	t.Parallel()

	marked := make([]string, 10)
	for i := range marked {
		marked[i] = strings.Repeat("Z", 100<<10)
	}

	shorter := strings.Repeat("s", 600<<10)

	for range 50 {
		require.Equal(t, want(marked...), respond(t, marked...))

		got := respond(t, shorter)
		require.Equal(t, want(shorter), got)
		require.NotContains(t, got, "Z")

		got = respond(t, "small")
		require.Equal(t, want("small"), got)
	}
}

// Concurrent large responses through the pooled writer each send exactly
// their own bytes. Run under -race -count=20 for the interleavings.
func Test_WriteResponse_concurrentLargeResponses(t *testing.T) {
	t.Parallel()

	const writers = 16

	var wg sync.WaitGroup

	for g := range writers {
		wg.Go(func() {
			mark := string(rune('a' + g))

			for i := range 8 {
				// From 64 KiB to past 2 MiB, so several classes are shared.
				size := (64 << 10) << ((g + i) % 6)
				body := strings.Repeat(mark, size/4)
				bodies := []string{body, body, body, body}

				if got := respond(t, bodies...); got != want(bodies...) {
					assert.Fail(t, "a response held other bytes", "writer %d round %d, %d bytes", g, i, len(got))
				}
			}
		})
	}

	wg.Wait()
}

// keepingWrite is a ResponseWriter whose Write fails but hands the slice it
// was given, not a copy, to a goroutine that reads it after Write returned, as
// an HTTP/2 connection can still be framing a body when the handler's Write
// returns errStreamClosed. sent is what p held when Write was called; the
// goroutine reports whether p still holds it once release is closed.
type keepingWrite struct {
	header  http.Header
	release <-chan struct{}
	same    chan bool
}

func (k *keepingWrite) Header() http.Header { return k.header }
func (*keepingWrite) WriteHeader(int)       {}

func (k *keepingWrite) Write(p []byte) (int, error) {
	sent := string(p)

	go func() {
		<-k.release
		k.same <- string(p) == sent
	}()

	return 0, errors.New("stream closed")
}

// A response whose Write failed keeps its buffer for good: the goroutine that
// read it after the failed Write reads the bytes that were written, although
// concurrent large responses, which succeed, ran and took buffers in the
// meantime. Every read waits until all the responses are done, so a buffer
// given back after its failed Write is caught by whichever later response
// took it. Run under -race.
func Test_WriteResponse_failedWriteKeepsItsBuffer(t *testing.T) {
	t.Parallel()

	const (
		writers = 16
		rounds  = 20
	)

	release := make(chan struct{})
	same := make(chan bool, writers*rounds)

	var wg sync.WaitGroup

	for g := range writers {
		wg.Go(func() {
			for i := range rounds {
				size := (200 << 10) + (i << 10)
				failed := strings.Repeat(string(rune('a'+g)), size)
				rw := &keepingWrite{header: http.Header{}, release: release, same: same}

				query.WriteResponse(rw, receiveEnvelope(), func(w *query.Writer) {
					w.String("Body", failed)
				})

				later := strings.Repeat(string(rune('A'+g)), size)
				if got := respond(t, later); got != want(later) {
					assert.Fail(t, "a response held other bytes", "writer %d round %d", g, i)
				}
			}
		})
	}

	wg.Wait()
	close(release)

	for range writers * rounds {
		require.True(t, <-same, "a failed Write's buffer was reused while it was read")
	}
}

// The room taken for a body before writing it does not cover what escaping
// adds, so the writer grows again inside a large body.
func Test_Writer_escapesALargeBody(t *testing.T) {
	t.Parallel()

	body := strings.Repeat("a&b<", 64<<10)
	w := query.NewWriter(query.Options{})
	w.String("Body", body)

	escaped := strings.Repeat("a&amp;b&lt;", 64<<10)
	assert.Equal(t, "<Body>"+escaped+"</Body>", string(w.Bytes()))
}

func Test_Writer_largeBlob(t *testing.T) {
	t.Parallel()

	blob := []byte(strings.Repeat("blob", 100<<10))
	w := query.NewWriter(query.Options{})
	w.String("Before", "x")
	w.Blob("Blob", blob)

	assert.Equal(t, "<Before>x</Before><Blob>"+base64.StdEncoding.EncodeToString(blob)+"</Blob>", string(w.Bytes()))
}

// BenchmarkWriteResponse is the query writer on the shapes of a ReceiveMessage
// response: one body of each payload size, and the batches of ten that the
// system bench receives, each body shrunk so ten fit 1 MiB.
func BenchmarkWriteResponse(b *testing.B) {
	cells := []struct {
		name  string
		count int
		size  int
	}{
		{"bodies=1/size=256B", 1, 256},
		{"bodies=1/size=64KiB", 1, 64 << 10},
		{"bodies=1/size=1MiB", 1, 1 << 20},
		{"bodies=10/size=256B", 10, 256},
		{"bodies=10/size=64KiB", 10, 64 << 10},
		{"bodies=10/size=102KiB", 10, (1 << 20) / 10},
	}

	for _, c := range cells {
		b.Run(c.name, func(b *testing.B) {
			bodies := make([]string, c.count)
			for i := range bodies {
				bodies[i] = strings.Repeat(strconv.Itoa(i), c.size)
			}

			env := receiveEnvelope()
			encode := func(w *query.Writer) {
				for _, body := range bodies {
					w.String("Body", body)
				}
			}
			sink := discard{header: make(http.Header)}

			b.ReportAllocs()
			b.SetBytes(int64(c.count * c.size))

			for b.Loop() {
				query.WriteResponse(sink, env, encode)
			}
		})
	}
}

// discard is a ResponseWriter that keeps nothing, so a benchmark counts the
// writer's allocations and not a recorder's copy of the response.
type discard struct{ header http.Header }

func (d discard) Header() http.Header       { return d.header }
func (discard) Write(p []byte) (int, error) { return len(p), nil }
func (discard) WriteHeader(int)             {}
