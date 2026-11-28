package gateway_test

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/request"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stallListener hands out connections whose next write after stall is set
// waits stallFor first, as a write does to a client that has stopped reading
// its answer.
type stallListener struct {
	net.Listener

	stall *atomic.Bool
}

const stallFor = 1500 * time.Millisecond

func (l stallListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err //nolint:wrapcheck // net.Listener: the error of the Accept it delegates to.
	}

	return stallConn{Conn: conn, stall: l.stall}, nil
}

type stallConn struct {
	net.Conn

	stall *atomic.Bool
}

func (c stallConn) Write(p []byte) (int, error) {
	if c.stall.Swap(false) {
		time.Sleep(stallFor)
	}

	return c.Conn.Write(p) //nolint:wrapcheck // net.Conn: the error of the Write it delegates to.
}

// Test_Gateway_AnswerKeepsTheNextRequest is SQ-549. A handler that answers
// without reading its request's body, from a client that sent it whole, keeps
// the connection, and the next request on it is served with a live context:
// whatever the answer, the time it takes to reach the client, and when its
// head is written.
func Test_Gateway_AnswerKeepsTheNextRequest(t *testing.T) {
	var stall atomic.Bool

	live := make(chan error, 4)

	early := sqsRegistration(func(w http.ResponseWriter, rc *request.Context) {
		live <- rc.Request.Context().Err()

		switch rc.Request.Header.Get("X-Answer") {
		case "large":
			// Over the 2,048 bytes net/http holds back, so the head is
			// written from inside the handler; the client then stops
			// reading for a while after the handler returns.
			_, _ = io.WriteString(w, strings.Repeat("a", 3000))

			stall.Store(true)
		case "flushed":
			_, _ = io.WriteString(w, "flushed")
			_ = http.NewResponseController(w).Flush()

			stall.Store(true)

			_, _ = io.WriteString(w, "rest")
		case "late":
			// The head is written past the window from WriteHeader.
			w.WriteHeader(http.StatusOK)
			time.Sleep(1100 * time.Millisecond)
			_ = http.NewResponseController(w).Flush()
		case "read after":
			// The gateway read the rest when the answer started; a read of
			// the body now fails, and says why.
			w.WriteHeader(http.StatusOK)

			_, err := io.ReadAll(rc.Request.Body)
			_, _ = io.WriteString(w, fmt.Sprint(err))
		default:
			_, _ = io.WriteString(w, "next")
		}
	})

	server := httptest.NewUnstartedServer(newGateway(t, newSettings(), []service.Registration{early}).Handler())
	server.Listener = stallListener{Listener: server.Listener, stall: &stall}
	server.Start()

	defer server.Close()

	// The body is over the 4 KiB net/http reads ahead with the head, so what
	// the handler leaves is read from the connection.
	const stated = 20_000

	post := func(answer string) string {
		return "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/x-amz-json-1.0\r\n" +
			"X-Amz-Target: AmazonSQS.SendMessage\r\nAuthorization: " + signed("test", usEast1, nameSQS) + "\r\n" +
			"X-Answer: " + answer + "\r\nContent-Length: " + strconv.Itoa(stated) + "\r\n\r\n" +
			"{" + strings.Repeat(" ", stated-2) + "}"
	}

	for _, answer := range []string{"large", "flushed", "late"} {
		t.Run(answer, func(t *testing.T) {
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
			require.NoError(t, err)

			defer func() { _ = conn.Close() }()

			reader := bufio.NewReader(conn)

			for i, sent := range []string{answer, "next"} {
				_, err = io.WriteString(conn, post(sent))
				require.NoError(t, err)

				require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))

				resp, err := http.ReadResponse(reader, nil)
				require.NoError(t, err, "answer %d arrives", i)

				_, err = io.Copy(io.Discard, resp.Body)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())

				assert.Equal(t, http.StatusOK, resp.StatusCode)
				assert.False(t, resp.Close, "answer %d keeps the connection", i)
				require.NoError(t, <-live, "request %d is served with a live context", i)
			}
		})
	}

	t.Run("a read of the body after its answer started fails", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL,
			strings.NewReader("{"+strings.Repeat(" ", stated-2)+"}"))
		require.NoError(t, err)

		req.Header.Set("Content-Type", "application/x-amz-json-1.0")
		req.Header.Set("X-Amz-Target", "AmazonSQS.SendMessage")
		req.Header.Set("Authorization", signed("test", usEast1, nameSQS))
		req.Header.Set("X-Answer", "read after")

		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)

		defer func() { _ = resp.Body.Close() }()

		require.NoError(t, <-live)

		got, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, "gateway: the request body was read after its answer started", string(got))
	})
}
