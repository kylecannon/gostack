package gateway_test

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	sqsapi "github.com/kylecannon/gostack/internal/api/sqs"
	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/kylecannon/gostack/internal/request"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// smallCall is a request whose body is far under protocol.FreeBody: an S3 PUT
// ?lifecycle or an SQS json SendMessage, which the generated services decode
// whole before they answer.
type smallCall struct {
	name string
	head string
	body string
	s3   bool
}

// sqsCallHead is the head of an SQS json call to operation.
func sqsCallHead(operation string) string {
	return "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/x-amz-json-1.0\r\n" +
		"X-Amz-Target: AmazonSQS." + operation + "\r\nAuthorization: " + signed("test", usEast1, nameSQS) + "\r\n"
}

func smallCalls() []smallCall {
	return []smallCall{
		{
			name: "s3",
			head: "PUT /b?lifecycle HTTP/1.1\r\nHost: localhost\r\nAuthorization: " + signed("test", usEast1, nameS3) + "\r\n",
			body: "<LifecycleConfiguration><Rule><ID>r</ID><Status>Enabled</Status><Filter><Prefix>logs/</Prefix>" +
				"</Filter><Expiration><Days>1</Days></Expiration></Rule></LifecycleConfiguration>",
			s3: true,
		},
		{
			name: "json",
			head: sqsCallHead("SendMessage"),
			body: `{"QueueUrl":"http://localhost:4566/000000000000/q","MessageBody":"` + strings.Repeat("m", 256) + `"}`,
		},
		{
			name: "form",
			head: "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Type: " + formType + "\r\nAuthorization: " +
				signed("test", usEast1, nameSQS) + "\r\n",
			body: "Action=SendMessage&Version=2012-11-05&QueueUrl=http%3A%2F%2Flocalhost%3A4566%2F000000000000%2Fq" +
				"&MessageBody=" + strings.Repeat("m", 256),
		},
	}
}

// smallConn is a connection that sends request bodies by hand, by their stated
// length or in HTTP chunks.
type smallConn struct {
	net.Conn

	reader  *bufio.Reader
	chunked bool
}

// dialSmall connects to server.
func dialSmall(t *testing.T, server *httptest.Server, chunked bool) *smallConn {
	t.Helper()

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", server.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return &smallConn{Conn: conn, reader: bufio.NewReader(conn), chunked: chunked}
}

// openSmall connects to server and sends call's head, framed for a body of
// call's length or chunked.
func openSmall(t *testing.T, server *httptest.Server, call smallCall, chunked bool) *smallConn {
	t.Helper()

	conn := dialSmall(t, server, chunked)
	conn.head(t, call.head, len(call.body))

	return conn
}

// head sends a request's head, framed for a body of length bytes or chunked.
func (c *smallConn) head(t *testing.T, head string, length int) {
	t.Helper()

	framing := "Content-Length: " + strconv.Itoa(length) + "\r\n\r\n"
	if c.chunked {
		framing = "Transfer-Encoding: chunked\r\n\r\n"
	}

	_, err := c.Write([]byte(head + framing))
	require.NoError(t, err)
}

// send sends part of the body.
func (c *smallConn) send(t *testing.T, part string) {
	t.Helper()

	if c.chunked {
		part = strconv.FormatInt(int64(len(part)), 16) + "\r\n" + part + "\r\n"
	}

	_, err := c.Write([]byte(part))
	require.NoError(t, err)
}

// end sends the end of a chunked body.
func (c *smallConn) end(t *testing.T) {
	t.Helper()

	if c.chunked {
		_, err := c.Write([]byte("0\r\n\r\n"))
		require.NoError(t, err)
	}
}

// answer reads the next response, waiting at most wait.
func (c *smallConn) answer(t *testing.T, wait time.Duration) (status int, body string) {
	t.Helper()

	require.NoError(t, c.SetReadDeadline(time.Now().Add(wait)))

	resp, err := http.ReadResponse(c.reader, nil)
	if err != nil {
		t.Errorf("no answer: %v", err)

		return 0, ""
	}

	answer, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	return resp.StatusCode, string(answer)
}

// closed reports whether the server closes the connection within wait, with
// nothing more sent on it.
func (c *smallConn) closed(t *testing.T, wait time.Duration) bool {
	t.Helper()

	require.NoError(t, c.SetReadDeadline(time.Now().Add(wait)))

	_, err := c.reader.ReadByte()

	return err != nil && !errors.Is(err, os.ErrDeadlineExceeded)
}

// eachSmall runs check on every small call, by stated length and chunked, at
// once.
func eachSmall(t *testing.T, check func(t *testing.T, call smallCall, chunked bool)) {
	t.Helper()

	var wg sync.WaitGroup

	for _, call := range smallCalls() {
		for _, chunked := range []bool{false, true} {
			name := call.name + "/stated"
			if chunked {
				name = call.name + "/chunked"
			}

			wg.Go(func() {
				t.Run(name, func(t *testing.T) { check(t, call, chunked) })
			})
		}
	}

	wg.Wait()
}

// Test_Gateway_StalledSmallBody: a body far under 64 KiB that sends part of
// itself, by stated length and chunked, and then sends nothing, is answered
// once the idle timeout passes, with the answer a stalled body over 64 KiB
// gets: S3's 400 RequestTimeout, or the 400 a json service gives a body it
// cannot read. The connection is closed after the answer.
func Test_Gateway_StalledSmallBody(t *testing.T) {
	withInFlight(t, 2*time.Second)
	withBodyIdle(t)

	server := httptest.NewServer(wideGateway(t))
	defer server.Close()

	eachSmall(t, func(t *testing.T, call smallCall, chunked bool) {
		conn := openSmall(t, server, call, chunked)
		conn.send(t, call.body[:len(call.body)/2])

		start := time.Now()
		status, body := conn.answer(t, 10*testIdle)

		assert.GreaterOrEqual(t, time.Since(start), testIdle-testIdle/10, "answered by the idle timeout")
		assert.Equal(t, http.StatusBadRequest, status, body)
		assert.True(t, conn.closed(t, 10*testIdle), "the connection is closed after the answer")

		if call.s3 {
			assert.Contains(t, body, "<Code>RequestTimeout</Code>")
			assert.Contains(t, body, "Idle connections will be closed.")
		} else {
			assert.NotContains(t, body, throttled)
		}
	})

	_, held := protocol.InFlight()
	assert.Zero(t, held, "the stalled bodies hold nothing")
}

// Test_Gateway_TrickledSmallBody: a body far under 64 KiB that arrives a few
// bytes at a time, each part well within the idle timeout and the whole well
// past it, is decoded whole and answered by its service: each part renews the
// window.
func Test_Gateway_TrickledSmallBody(t *testing.T) {
	withInFlight(t, 2*time.Second)
	withBodyIdle(t)

	server := httptest.NewServer(wideGateway(t))
	defer server.Close()

	const parts = 8

	eachSmall(t, func(t *testing.T, call smallCall, chunked bool) {
		conn := openSmall(t, server, call, chunked)
		step := len(call.body)/parts + 1

		for rest := call.body; rest != ""; {
			n := min(step, len(rest))
			conn.send(t, rest[:n])
			rest = rest[n:]

			time.Sleep(testIdle / 3)
		}

		conn.end(t)

		status, body := conn.answer(t, 10*testIdle)

		assert.Equal(t, http.StatusNotImplemented, status, body)
		assert.NotContains(t, body, "RequestTimeout")
	})
}

// Test_Gateway_SmallBodyDeadlineEnds: a request whose small body was read
// whole, and read once more past its end, as a handler that drains its body
// does, and that is then held open past the idle timeout, as an SQS long poll
// is, keeps its context and is answered however long it is held, whether it
// gave its charge back first (protocol.ReleaseBody) or not; the same
// connection serves the next request. net/http clears the read deadline when
// the body reaches its end and starts reading the connection for the next
// request; the read past the end sets the meter's deadline again after that,
// and only the meter clears it, at the end of the body. A deadline left in
// place would end that connection read, which cancels the request's context.
func Test_Gateway_SmallBodyDeadlineEnds(t *testing.T) {
	withInFlight(t, 2*time.Second)
	withBodyIdle(t)

	const hold = 3 * testIdle

	reg := service.Registration{
		Metadata: sqsapi.Metadata,
		Serve: func(w http.ResponseWriter, rc *request.Context) {
			body, err := protocol.ReadRequest(rc.Request)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)

				return
			}

			if strings.Contains(string(body), "release") {
				protocol.ReleaseBody(rc.Request.Context())
			}

			_, _ = io.Copy(io.Discard, rc.Request.Body)

			select {
			case <-time.After(hold):
			case <-rc.Request.Context().Done():
				http.Error(w, "the request's context ended while it was held", http.StatusInternalServerError)

				return
			}

			_, _ = w.Write([]byte(strconv.Itoa(len(body))))
		},
	}

	server := httptest.NewServer(newGateway(t, newSettings(), []service.Registration{reg}).Handler())
	defer server.Close()

	for _, chunked := range []bool{false, true} {
		conn := dialSmall(t, server, chunked)

		for _, body := range []string{
			`{"x":"` + strings.Repeat("a", 256) + `"}`,
			`{"x":"` + strings.Repeat("a", 256) + `","release":1}`,
			`{"x":"` + strings.Repeat("a", 256) + `"}`,
		} {
			conn.head(t, sqsCallHead("ReceiveMessage"), len(body))
			conn.send(t, body)
			conn.end(t)

			status, answer := conn.answer(t, hold+10*testIdle)

			assert.Equal(t, http.StatusOK, status, answer)
			assert.Equal(t, strconv.Itoa(len(body)), answer)
		}
	}
}
