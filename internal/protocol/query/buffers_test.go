package query_test

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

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

// readingWrite is a ResponseWriter whose Write hands the slice it was given,
// not a copy, to another goroutine, which reads it a little later, as an
// HTTP/2 connection frames a body after the handler handed it over, and
// returns once that read is done. A buffer given back for reuse before the
// Write returned would be filled by another response while it is read.
type readingWrite struct {
	header http.Header
	want   string
	same   bool
}

func (r *readingWrite) Header() http.Header { return r.header }
func (*readingWrite) WriteHeader(int)       {}

func (r *readingWrite) Write(p []byte) (int, error) {
	done := make(chan bool)

	go func() {
		time.Sleep(100 * time.Microsecond)
		done <- string(p) == r.want
	}()

	r.same = <-done

	return len(p), nil
}

// Each response's buffer stays its own until its Write returns: concurrent
// large responses, each read by another goroutine during its Write, read
// exactly their own bytes. Run under -race, which also reports a fill of a
// buffer still being read.
func Test_WriteResponse_bufferStaysOwnUntilWriteReturns(t *testing.T) {
	t.Parallel()

	const writers = 16

	var wg sync.WaitGroup

	for g := range writers {
		wg.Go(func() {
			for i := range 20 {
				body := strings.Repeat(string(rune('a'+g)), (200<<10)+(i<<10))
				bodies := []string{body, body}
				rw := &readingWrite{header: http.Header{}, want: want(bodies...)}
				env := receiveEnvelope()

				query.WriteResponse(rw, env, func(w *query.Writer) {
					for _, b := range bodies {
						w.String("Body", b)
					}
				})

				if !rw.same {
					assert.Fail(t, "a response's bytes changed while its Write read them", "writer %d round %d", g, i)
				}
			}
		})
	}

	wg.Wait()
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
