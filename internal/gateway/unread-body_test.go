package gateway_test

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/request"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_Gateway_AnswerBeforeTheBody is SQ-320. A handler that answers without
// reading its request's body (S3 answers a PutObject to a bucket that does not
// exist so) gets its answer to a client that stopped sending,
// and the server gives back the connection soon after: net/http would read the
// rest of the body, under 256 KiB, before writing the answer, with no
// deadline. A client that sends its whole body still reads the answer, and a
// handler that reads its body keeps the connection open for the next request.
func Test_Gateway_AnswerBeforeTheBody(t *testing.T) {
	early := sqsRegistration(func(w http.ResponseWriter, rc *request.Context) {
		if rc.Request.Header.Get("X-Read") != "" {
			_, _ = io.Copy(io.Discard, rc.Request.Body)
		}

		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "early")

		// An answer flushed before the handler ends, which goes on working.
		if rc.Request.Header.Get("X-Flush") != "" {
			_ = http.NewResponseController(w).Flush()

			time.Sleep(2 * time.Second)
		}
	})

	server := httptest.NewServer(newGateway(t, newSettings(), []service.Registration{early}).Handler())
	defer server.Close()

	const stated = 100_000

	head := func(extra string) string {
		return "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/x-amz-json-1.0\r\n" +
			"X-Amz-Target: AmazonSQS.SendMessage\r\nAuthorization: " + signed("test", usEast1, nameSQS) + "\r\n" +
			extra + "Content-Length: " + strconv.Itoa(stated) + "\r\n\r\n"
	}

	dial := func(t *testing.T) (net.Conn, *bufio.Reader) {
		t.Helper()

		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })

		return conn, bufio.NewReader(conn)
	}

	// answer reads the answer and returns its status and whether it closes
	// the connection.
	answer := func(t *testing.T, conn net.Conn, reader *bufio.Reader) (int, bool) {
		t.Helper()

		require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))

		resp, err := http.ReadResponse(reader, nil)
		require.NoError(t, err, "the answer arrives")

		defer func() { _ = resp.Body.Close() }()

		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, "early", string(body))

		return resp.StatusCode, resp.Close
	}

	t.Run("a client that stopped sending gets the answer and the connection back", func(t *testing.T) {
		conn, reader := dial(t)

		_, err := conn.Write([]byte(head("") + "{" + strings.Repeat(" ", 999)))
		require.NoError(t, err)

		status, closes := answer(t, conn, reader)
		assert.Equal(t, http.StatusBadRequest, status)
		assert.True(t, closes, "the answer closes the connection")

		_, err = reader.ReadByte()
		assert.ErrorIs(t, err, io.EOF, "the server closes the connection")
	})

	t.Run("a client that sends its whole body reads the answer", func(t *testing.T) {
		conn, reader := dial(t)

		_, err := conn.Write([]byte(head("") + "{" + strings.Repeat(" ", stated-2) + "}"))
		require.NoError(t, err)

		status, _ := answer(t, conn, reader)
		assert.Equal(t, http.StatusBadRequest, status)
	})

	// SQ-549: a client that waits for 100 Continue before it sends its body,
	// which an early answer never asks for, gets the answer at once and the
	// connection back within about a second. net/http reads for the body after
	// it has sent the answer, and with no deadline that read waited on a
	// client that would never send.
	// The value is matched as a token, as net/http matches it to send the
	// 100 Continue, so one that lists another expectation after it is one too.
	for _, expect := range []string{"100-continue", "100-continue, x"} {
		t.Run("an Expect: "+expect+" body never asked for", func(t *testing.T) {
			conn, reader := dial(t)

			sent := time.Now()

			_, err := conn.Write([]byte(head("Expect: " + expect + "\r\n")))
			require.NoError(t, err)

			status, closes := answer(t, conn, reader)
			assert.Equal(t, http.StatusBadRequest, status)
			assert.True(t, closes, "the answer closes the connection")
			assert.Less(t, time.Since(sent), 500*time.Millisecond, "the answer is sent at once")

			require.NoError(t, conn.SetReadDeadline(time.Now().Add(1500*time.Millisecond)))

			_, err = reader.ReadByte()
			assert.ErrorIs(t, err, io.EOF, "the server closes the connection")
		})
	}

	// SQ-549: an answer flushed while its handler goes on working has net/http
	// read the rest of the body there and then, before the handler ends, so the
	// read deadline is set when the answer starts, not only after the handler.
	t.Run("an answer flushed early to a client that stopped", func(t *testing.T) {
		conn, reader := dial(t)

		sent := time.Now()

		_, err := conn.Write([]byte(head("X-Flush: 1\r\n") + "{" + strings.Repeat(" ", 999)))
		require.NoError(t, err)

		require.NoError(t, conn.SetReadDeadline(sent.Add(1500*time.Millisecond)))

		resp, err := http.ReadResponse(reader, nil)
		require.NoError(t, err, "the head arrives within the window, before the handler ends")

		defer func() { _ = resp.Body.Close() }()

		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		assert.True(t, resp.Close, "the answer closes the connection")
	})

	t.Run("an answer flushed early after the whole body keeps the connection", func(t *testing.T) {
		conn, reader := dial(t)

		for range 2 {
			_, err := conn.Write([]byte(head("X-Flush: 1\r\n") + "{" + strings.Repeat(" ", stated-2) + "}"))
			require.NoError(t, err)

			_, closes := answer(t, conn, reader)
			assert.False(t, closes, "the rest read at the flush keeps the connection past the window")
		}
	})

	// SQ-549: a client that keeps sending a byte at a time, each inside the
	// idle window, gets its answer when the read's total runs out, and the
	// connection back. Each byte renewing the window held the answer for as
	// long as the body lasted.
	t.Run("a body that trickles in gets the answer within the total", func(t *testing.T) {
		conn, reader := dial(t)

		sent := time.Now()

		_, err := conn.Write([]byte(head("") + "{"))
		require.NoError(t, err)

		stop := make(chan struct{})
		defer close(stop)

		go func() {
			tick := time.NewTicker(900 * time.Millisecond)
			defer tick.Stop()

			for {
				select {
				case <-stop:
					return
				case <-tick.C:
					_, werr := conn.Write([]byte(" "))
					if werr != nil {
						return
					}
				}
			}
		}()

		require.NoError(t, conn.SetReadDeadline(sent.Add(8*time.Second)))

		resp, err := http.ReadResponse(reader, nil)
		require.NoError(t, err, "the answer arrives")

		defer func() { _ = resp.Body.Close() }()

		assert.Less(t, time.Since(sent), 6500*time.Millisecond, "the answer comes within the total and a window")
		assert.True(t, resp.Close, "the answer closes the connection")

		_, _ = io.Copy(io.Discard, resp.Body)

		_, err = reader.ReadByte()
		assert.ErrorIs(t, err, io.EOF, "the server closes the connection")
	})

	t.Run("a handler that reads its body keeps the connection", func(t *testing.T) {
		conn, reader := dial(t)

		for range 2 {
			_, err := conn.Write([]byte(head("X-Read: 1\r\n") + "{" + strings.Repeat(" ", stated-2) + "}"))
			require.NoError(t, err)

			_, closes := answer(t, conn, reader)
			assert.False(t, closes, "an answer after the whole body keeps the connection")
		}
	})
}
