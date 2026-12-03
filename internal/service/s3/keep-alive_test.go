package s3_test

import (
	"bufio"
	"cmp"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rawClient is one HTTP/1.1 connection to an S3 edge server, written by hand
// so a test can hold back the end of a body.
type rawClient struct {
	t      *testing.T
	conn   net.Conn
	reader *bufio.Reader
	host   string
}

func dialRaw(t *testing.T, srv *httptest.Server) *rawClient {
	t.Helper()

	conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
	require.NoError(t, err)

	t.Cleanup(func() { _ = conn.Close() })

	return &rawClient{t: t, conn: conn, reader: bufio.NewReader(conn), host: srv.Listener.Addr().String()}
}

// write sends one request whose body ends with tail bytes held back; a body
// framed HTTP chunked states no Content-Length.
func (c *rawClient) write(method, target string, header []string, body string, tail int) {
	c.t.Helper()

	lines := append([]string{
		method + " " + target + " HTTP/1.1",
		"Host: " + c.host,
		"Authorization: " + rawAuthorization,
	}, header...)

	if !strings.Contains(strings.Join(header, "\n"), "Transfer-Encoding") {
		lines = append(lines, "Content-Length: "+strconv.Itoa(len(body)))
	}

	_, err := io.WriteString(c.conn, strings.Join(lines, "\r\n")+headEnd+body[:len(body)-tail])
	require.NoError(c.t, err)
}

// waits asserts the server has not answered within 200 ms, then sends tail.
func (c *rawClient) waits(tail string) {
	c.t.Helper()

	require.NoError(c.t, c.conn.SetReadDeadline(time.Now().Add(200*time.Millisecond)))

	_, err := c.reader.Peek(1)
	require.ErrorIs(c.t, err, os.ErrDeadlineExceeded, "S3 waits for the end of the body before it answers")

	_, err = io.WriteString(c.conn, tail)
	require.NoError(c.t, err)
}

// answer reads one answer: its status, whether it closes the connection, and
// its body.
func (c *rawClient) answer() (status int, closes bool, body string) {
	c.t.Helper()

	require.NoError(c.t, c.conn.SetDeadline(time.Now().Add(10*time.Second)))

	resp, err := http.ReadResponse(c.reader, nil)
	require.NoError(c.t, err, "the answer arrives on the connection")

	defer func() { require.NoError(c.t, resp.Body.Close()) }()

	got, err := io.ReadAll(resp.Body)
	require.NoError(c.t, err)

	return resp.StatusCode, resp.Close, string(got)
}

// header reads one answer and returns the value of its header name.
func (c *rawClient) header(name string) string {
	c.t.Helper()

	require.NoError(c.t, c.conn.SetDeadline(time.Now().Add(10*time.Second)))

	resp, err := http.ReadResponse(c.reader, nil)
	require.NoError(c.t, err)

	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	return resp.Header.Get(name)
}

// httpChunked frames body as an HTTP/1.1 chunked body, in chunks of size.
func httpChunked(body string, size int) string {
	var b strings.Builder

	for rest := body; rest != ""; {
		n := min(size, len(rest))
		b.WriteString(strconv.FormatInt(int64(n), 16) + "\r\n" + rest[:n] + "\r\n")
		rest = rest[n:]
	}

	b.WriteString("0\r\n\r\n")

	return b.String()
}

const (
	lastHTTPChunk = len("0\r\n\r\n")

	// headerChunked frames a request body HTTP chunked.
	headerChunked = "Transfer-Encoding: chunked"
)

// TestAStreamedPutObjectKeepsTheConnection is SQ-320. A streamed PutObject
// keeps its connection. Each body below is over 64 KiB, in several chunks, and
// is sent without its last bytes (the CRLF that ends an aws-chunked body, or
// the last chunk of an HTTP chunked one): S3 must not answer until they
// arrive, and then answers 200 without Connection: close, and a GET of the
// object is served on the same connection.
func TestAStreamedPutObjectKeepsTheConnection(t *testing.T) {
	srv := startEdgeServer(t, nil)

	const chunk = 64 << 10

	payload := strings.Repeat("abcdefgh", (3*chunk+chunk/2)/8)

	crc := make([]byte, 4)
	binary.BigEndian.PutUint32(crc, crc32.ChecksumIEEE([]byte(payload)))
	trailerLine := "x-amz-checksum-crc32:" + base64.StdEncoding.EncodeToString(crc) + "\r\n"

	// awsChunked frames payload as aws-chunked, each chunk header given ext,
	// followed by trailer lines and the blank line that ends the body.
	awsChunked := func(ext, trailer string) string {
		var b strings.Builder

		for rest := payload; rest != ""; {
			n := min(chunk, len(rest))
			b.WriteString(strconv.FormatInt(int64(n), 16) + ext + "\r\n" + rest[:n] + "\r\n")
			rest = rest[n:]
		}

		b.WriteString("0" + ext + "\r\n" + trailer + "\r\n")

		return b.String()
	}

	signature := ";chunk-signature=" + strings.Repeat("0", 64)
	decoded := "X-Amz-Decoded-Content-Length: " + strconv.Itoa(len(payload))
	unsigned := []string{
		"Content-Encoding: aws-chunked", "X-Amz-Content-Sha256: STREAMING-UNSIGNED-PAYLOAD-TRAILER", decoded,
	}
	withTrailer := append([]string{"X-Amz-Trailer: x-amz-checksum-crc32"}, unsigned...)
	chunked := headerChunked

	const lastCRLF = len("\r\n")

	for _, tt := range []struct {
		name   string
		header []string
		body   string
		tail   int // the bytes held back until S3 is seen to wait for them
	}{
		{"an HTTP chunked body", []string{chunked}, httpChunked(payload, chunk), lastHTTPChunk},
		{"an aws-chunked body with Content-Length", unsigned, awsChunked("", ""), lastCRLF},
		{"an aws-chunked body with a trailer", withTrailer, awsChunked("", trailerLine), lastCRLF},
		{
			"a signed aws-chunked body",
			[]string{"Content-Encoding: aws-chunked", "X-Amz-Content-Sha256: STREAMING-AWS4-HMAC-SHA256-PAYLOAD", decoded},
			awsChunked(signature, ""),
			lastCRLF,
		},
		{
			"an aws-chunked body sent HTTP chunked",
			append([]string{chunked}, withTrailer...),
			httpChunked(awsChunked("", trailerLine), chunk),
			lastHTTPChunk,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := dialRaw(t, srv)

			c.write(http.MethodPut, bucketPath, nil, "", 0)
			c.answer()

			c.write(http.MethodPut, bucketPath+"/key", tt.header, tt.body, tt.tail)
			c.waits(tt.body[len(tt.body)-tt.tail:])

			status, closes, got := c.answer()
			require.Equal(t, http.StatusOK, status, got)
			assert.False(t, closes, "the PutObject answer keeps the connection")

			c.write(http.MethodGet, bucketPath+"/key", nil, "", 0)

			status, _, got = c.answer()
			assert.Equal(t, http.StatusOK, status)
			assert.Len(t, got, len(payload), "the GET is served on the same connection")
			assert.Equal(t, crc32.ChecksumIEEE([]byte(payload)), crc32.ChecksumIEEE([]byte(got)), "with the object stored")
		})
	}
}

// TestAChunkedBodyKeepsTheConnection is SQ-549. S3's xml reader stops at the
// root element's end tag, and the form reader at the boundary after the file,
// and an HTTP chunked body still has its last chunk after them. net/http reads
// that chunk before it writes the answer, under the gateway's one-second
// deadline (gateway.unreadBody), so no reader has to read past what it decodes
// for the answer to a CompleteMultipartUpload, a DeleteObjects or a PostObject
// to keep its connection. Each body is sent without its last chunk; S3 must
// wait for it, answer without Connection: close, and serve the next request on
// the same connection.
func TestAChunkedBodyKeepsTheConnection(t *testing.T) {
	srv := startEdgeServer(t, nil)
	chunked := []string{headerChunked}
	uploadID := regexp.MustCompile(`<UploadId>([^<]+)</UploadId>`)

	for _, tt := range []struct {
		name string
		// call sets up the request on c and returns its method, target and
		// body; header adds to its headers.
		call   func(t *testing.T, c *rawClient) (method, target, body string)
		header []string
		status int
	}{
		{
			// A form is not xml, but mime/multipart also stops at the boundary
			// after the file, before the end of the body.
			name: "PostObject", header: []string{"Content-Type: multipart/form-data; boundary=keep"},
			status: http.StatusNoContent,
			call: func(*testing.T, *rawClient) (string, string, string) {
				return http.MethodPost, bucketPath, "--keep\r\nContent-Disposition: form-data; name=\"key\"\r\n\r\nposted\r\n" +
					"--keep\r\nContent-Disposition: form-data; name=\"file\"; filename=\"f\"\r\n\r\n" +
					strings.Repeat("p", 1000) + "\r\n--keep--\r\n"
			},
		},
		{
			name: "CompleteMultipartUpload",
			call: func(t *testing.T, c *rawClient) (string, string, string) {
				c.write(http.MethodPost, bucketPath+"/multi?uploads", nil, "", 0)

				status, _, got := c.answer()
				require.Equal(t, http.StatusOK, status, got)

				match := uploadID.FindStringSubmatch(got)
				require.Len(t, match, 2, got)

				c.write(http.MethodPut, bucketPath+"/multi?partNumber=1&uploadId="+match[1], nil, "part", 0)
				etag := c.header("ETag")
				require.NotEmpty(t, etag)

				return http.MethodPost, bucketPath + "/multi?uploadId=" + match[1],
					"<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>" + etag +
						"</ETag></Part></CompleteMultipartUpload>"
			},
		},
		{
			name: "DeleteObjects",
			call: func(t *testing.T, c *rawClient) (string, string, string) {
				c.write(http.MethodPut, bucketPath+"/gone", nil, "gone", 0)

				status, _, got := c.answer()
				require.Equal(t, http.StatusOK, status, got)

				return http.MethodPost, bucketPath + "?delete",
					"<Delete><Object><Key>gone</Key></Object><Quiet>true</Quiet></Delete>"
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := dialRaw(t, srv)

			c.write(http.MethodPut, bucketPath, nil, "", 0)
			c.answer()

			method, target, sent := tt.call(t, c)
			body := httpChunked(sent, 16)

			c.write(method, target, append(chunked, tt.header...), body, lastHTTPChunk)
			c.waits(body[len(body)-lastHTTPChunk:])

			status, closes, got := c.answer()
			require.Equal(t, cmp.Or(tt.status, http.StatusOK), status, got)
			assert.False(t, closes, "the %s answer keeps the connection", tt.name)

			c.write(http.MethodGet, bucketPath, nil, "", 0)

			status, _, got = c.answer()
			assert.Equal(t, http.StatusOK, status, "the next request is served on the same connection: %s", got)
		})
	}
}

// TestAnXMLBodyThatStopsAfterItsDocument is SQ-549. A client that sends a whole
// xml document and then nothing more, short of the length its body states or
// without the last chunk of a chunked body, gets its answer about a second
// later with Connection: close, and the server closes the connection: net/http
// reads what is left of the body under the gateway's one-second deadline
// (gateway.unreadBody), not under none. It holds with the in-flight bound off,
// where no meter reads the body, and on, where the body's meter, stated length
// or chunked, sets an idle deadline of its own and gives it up when the answer
// starts.
func TestAnXMLBodyThatStopsAfterItsDocument(t *testing.T) {
	srv := startEdgeServer(t, nil)

	const (
		doc    = "<Delete><Object><Key>gone</Key></Object><Quiet>true</Quiet></Delete>"
		stated = 60_000
	)

	for _, bound := range []int64{0, protocol.DefaultInFlight} {
		for _, tt := range []struct {
			name   string
			header []string
			body   string
			tail   int // the bytes never sent
		}{
			{"a stated length under 64 KiB", nil, doc + strings.Repeat(" ", stated-len(doc)), stated - len(doc)},
			{"a chunked body", []string{headerChunked}, httpChunked(doc, 16), lastHTTPChunk},
		} {
			t.Run(fmt.Sprintf("%s, in-flight bound %d", tt.name, bound), func(t *testing.T) {
				protocol.SetInFlight(bound)
				t.Cleanup(func() { protocol.SetInFlight(0) })

				c := dialRaw(t, srv)

				c.write(http.MethodPut, bucketPath, nil, "", 0)
				c.answer()

				sent := time.Now()

				c.write(http.MethodPost, bucketPath+"?delete", tt.header, tt.body, tt.tail)

				require.NoError(t, c.conn.SetReadDeadline(sent.Add(3*time.Second)))

				resp, err := http.ReadResponse(c.reader, nil)
				require.NoError(t, err, "the answer arrives within 3 s")

				got, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()

				assert.Equal(t, http.StatusOK, resp.StatusCode, string(got))
				assert.True(t, resp.Close, "the answer closes the connection")

				require.NoError(t, c.conn.SetReadDeadline(time.Now().Add(500*time.Millisecond)))

				_, err = c.reader.ReadByte()
				assert.ErrorIs(t, err, io.EOF, "the server closes the connection")
			})
		}
	}
}

// TestAnEarlyXMLErrorClosesTheConnection is SQ-549. An xml body that does not
// parse is answered at once, with most of what it states unsent: the answer
// closes the connection, and the server gives it back within about a second of
// the answer instead of waiting, with no deadline, for the rest of the body.
func TestAnEarlyXMLErrorClosesTheConnection(t *testing.T) {
	srv := startEdgeServer(t, nil)
	c := dialRaw(t, srv)

	c.write(http.MethodPut, bucketPath, nil, "", 0)
	c.answer()

	body := "<LifecycleConfiguration></Rule>" + strings.Repeat(" ", 100_000)
	c.write(http.MethodPut, bucketPath+"?lifecycle", nil, body, len(body)-1000)

	status, closes, got := c.answer()
	assert.Equal(t, http.StatusBadRequest, status, got)
	assert.Contains(t, got, "MalformedXML")
	assert.True(t, closes, "the answer closes the connection")

	require.NoError(t, c.conn.SetReadDeadline(time.Now().Add(1500*time.Millisecond)))

	_, err := c.reader.ReadByte()
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("the server kept the connection 1.5s after the answer")
	}

	assert.ErrorIs(t, err, io.EOF, "the server closes the connection")
}

// TestASlowBodyToAMissingBucketKeepsTheConnection is SQ-549. A PutObject to a
// bucket that does not exist is answered before its body is read; a client
// that is still sending it, slowly but steadily, gets the answer once it has
// sent the whole body, and keeps its connection for the next request.
func TestASlowBodyToAMissingBucketKeepsTheConnection(t *testing.T) {
	srv := startEdgeServer(t, nil)
	c := dialRaw(t, srv)

	const (
		piece  = 10 << 10
		pieces = 20 // 200 KiB at 50 KiB/s
	)

	body := strings.Repeat("x", piece*pieces)
	c.write(http.MethodPut, "/missing-bucket/key", nil, body, len(body))

	sent := make(chan time.Time, 1)

	go func() {
		// The server answers once the last piece is in, which can be before
		// this goroutine runs again after the write; the time is taken before
		// that write, so no answer can precede it.
		var last time.Time

		for range pieces {
			time.Sleep(200 * time.Millisecond)

			last = time.Now()

			_, err := io.WriteString(c.conn, body[:piece])
			if err != nil {
				break
			}
		}

		sent <- last
	}()

	status, closes, got := c.answer()
	answered := time.Now()

	assert.Equal(t, http.StatusNotFound, status, got)
	assert.Contains(t, got, "NoSuchBucket")
	assert.False(t, closes, "the answer keeps the connection")
	assert.False(t, answered.Before(<-sent), "the answer follows the whole body")

	c.write(http.MethodPut, bucketPath, nil, "", 0)

	status, _, got = c.answer()
	assert.Equal(t, http.StatusOK, status, "the next request is served on the connection: %s", got)
}

// TestAClosingRequestIsAnsweredAtOnce is SQ-549. A request that closes its
// connection after the answer (Connection: close) is answered without
// waiting for the rest of its body: net/http never reads that body before
// the answer, so the gateway does not either.
func TestAClosingRequestIsAnsweredAtOnce(t *testing.T) {
	srv := startEdgeServer(t, nil)
	c := dialRaw(t, srv)

	body := strings.Repeat("x", 60000)
	sent := time.Now()

	c.write(http.MethodPut, "/missing-bucket/key", []string{"Connection: close"}, body, len(body)-1000)

	status, closes, got := c.answer()
	assert.Equal(t, http.StatusNotFound, status, got)
	assert.True(t, closes, "the answer closes the connection")
	assert.Less(t, time.Since(sent), 200*time.Millisecond, "the answer is sent at once")
}

// TestABodyReadBeforeItsAnswerKeepsTheConnection is SQ-549. S3 reads a
// DeleteObjects body to its end to route it, before the gateway follows it; a
// request to a bucket that does not exist is then answered at once, and the
// connection is kept.
func TestABodyReadBeforeItsAnswerKeepsTheConnection(t *testing.T) {
	srv := startEdgeServer(t, nil)
	c := dialRaw(t, srv)

	doc := "<Delete><Object><Key>gone</Key></Object></Delete>"
	body := doc + strings.Repeat(" ", 200-len(doc))

	for range 2 {
		sent := time.Now()

		c.write(http.MethodPost, "/missing-bucket?delete", nil, body, 0)

		status, closes, got := c.answer()
		assert.Equal(t, http.StatusNotFound, status, got)
		assert.False(t, closes, "the answer keeps the connection")
		assert.Less(t, time.Since(sent), 500*time.Millisecond, "the answer is sent at once")
	}
}
