package s3_test

import (
	"bufio"
	"cmp"
	"encoding/base64"
	"encoding/binary"
	"errors"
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

const lastHTTPChunk = len("0\r\n\r\n")

// TestAStreamedPutObjectKeepsTheConnection is SQ-320. The gateway closes the
// connection after an answer whose request body was not read to its end
// (gateway.unreadBody), so S3 must read a PutObject's body to its end, the
// framing after the last aws-chunked chunk included, or every streamed upload
// would cost the client a new connection. Each body below is over 64 KiB, in
// several chunks, and is sent without its last bytes (the CRLF that ends an
// aws-chunked body, or the last chunk of an HTTP chunked one): S3 must not
// answer until they arrive, and then answers 200 without Connection: close,
// and a GET of the object is served on the same connection. A decoder that
// stopped at the last payload byte would answer early, closing the connection.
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
	chunked := "Transfer-Encoding: chunked"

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
// and an HTTP chunked body still has its last chunk after them: unless the
// reader reads its body to the end, the gateway sees a body that was not, and
// the answer to a CompleteMultipartUpload, a DeleteObjects or a PostObject
// closes the connection. Each body is sent without its last chunk; S3 must
// wait for it, answer without Connection: close, and serve the next request on
// the same connection.
func TestAChunkedBodyKeepsTheConnection(t *testing.T) {
	srv := startEdgeServer(t, nil)
	chunked := []string{"Transfer-Encoding: chunked"}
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
