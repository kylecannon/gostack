package gateway

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deadlineBody fails every read as a read past the connection's deadline.
type deadlineBody struct{}

func (deadlineBody) Read([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }
func (deadlineBody) Close() error             { return nil }

// errBody fails every read with err.
type errBody struct{ err error }

func (b errBody) Read([]byte) (int, error) { return 0, b.err }
func (errBody) Close() error               { return nil }

// Test_unreadBody_followsTheEndOfTheBody is the table S3's trackedBody had
// before the gateway's follower took its place (SQ-549): a body is unread
// until it is read to EOF or to its stated length, and only a read past the
// deadline counts as timed out.
func Test_unreadBody_followsTheEndOfTheBody(t *testing.T) {
	tests := []struct {
		name         string
		giveLength   int64
		giveRead     int
		wantUnread   bool
		wantTimedOut bool
	}{
		{name: "nothing read", giveLength: 5, giveRead: 0, wantUnread: true},
		{name: "part read", giveLength: 5, giveRead: 3, wantUnread: true},
		{name: "every byte read", giveLength: 5, giveRead: 5, wantUnread: false},
		{name: "chunked, not at its end", giveLength: -1, giveRead: 5, wantUnread: true},
		{name: "chunked, read to EOF", giveLength: -1, giveRead: 6, wantUnread: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/b/k", strings.NewReader("hello"))
			r.ContentLength = tt.giveLength

			sw := &statusWriter{ResponseWriter: httptest.NewRecorder()}
			body := &unreadBody{}
			body.follow(r)
			sw.body = body

			buf := make([]byte, tt.giveRead)

			for read := 0; read < tt.giveRead; {
				n, err := r.Body.Read(buf[read:])
				read += n

				if err != nil {
					break
				}
			}

			assert.Equal(t, tt.wantUnread, sw.RequestBodyUnread())
			assert.False(t, body.timedOut.Load())
		})
	}

	t.Run("a request with no body has nothing unread", func(t *testing.T) {
		sw := &statusWriter{ResponseWriter: httptest.NewRecorder(), body: &unreadBody{}}
		sw.body.follow(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/b/k", http.NoBody))

		assert.False(t, sw.RequestBodyUnread())
	})

	t.Run("an HTTP/2 body is not followed", func(t *testing.T) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPut, "/b/k", strings.NewReader("hello"))
		r.ProtoMajor, r.ProtoMinor = 2, 0

		sw := &statusWriter{ResponseWriter: httptest.NewRecorder(), body: &unreadBody{}}
		sw.body.follow(r)

		assert.False(t, sw.RequestBodyUnread())
	})

	t.Run("a gzip body is followed as sent, below its decoding", func(t *testing.T) {
		// Twenty bytes that are not gzip, of the 1000 the request states, and
		// the rest still to come.
		sent := io.NopCloser(io.MultiReader(strings.NewReader(strings.Repeat("x", 20)), errBody{err: io.ErrNoProgress}))
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", sent)
		gz := &gzipBody{src: r.Body, stated: 1000}
		r.Body, r.ContentLength = gz, -1

		body := &unreadBody{}
		body.follow(r)

		assert.Same(t, gz, r.Body, "the handler still reads the decoded body")
		assert.Same(t, body, gz.src, "the body as sent is followed")
		assert.Equal(t, int64(1000), body.length)

		_, err := r.Body.Read(make([]byte, 4))
		require.Error(t, err, "the body does not decode")
		assert.True(t, body.remains(), "a decode error is not the end of the body")
	})

	t.Run("only a read past the deadline is timed out", func(t *testing.T) {
		for name, give := range map[string]io.ReadCloser{
			"deadline":          deadlineBody{},
			"gzip header":       errBody{err: io.ErrUnexpectedEOF},
			"connection closed": errBody{err: io.ErrClosedPipe},
		} {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", give)
			r.ContentLength = 1000

			body := &unreadBody{}
			body.follow(r)

			_, _ = r.Body.Read(make([]byte, 8))

			assert.Equal(t, name == "deadline", body.timedOut.Load(), name)
			assert.True(t, body.remains(), name)
		}
	})
}
