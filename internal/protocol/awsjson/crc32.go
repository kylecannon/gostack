package awsjson

import (
	"hash/crc32"
	"net/http"
	"strconv"
)

// crcHeader carries the CRC32 (IEEE) of the response body, in decimal, as
// DynamoDB sends it on every response. The AWS SDKs' DynamoDB clients check it
// against the body they read.
const crcHeader = "X-Amz-Crc32"

// crcWriter marks a response whose body's checksum goes in crcHeader.
type crcWriter struct {
	http.ResponseWriter
}

// Unwrap lets http.ResponseController reach the writer underneath.
func (c crcWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// WithCRC32 returns w marked so that WriteResponse and WriteError send the
// X-Amz-Crc32 header over the body they write. A service whose clients expect
// it, DynamoDB, wraps its writer once where its requests arrive.
func WithCRC32(w http.ResponseWriter) http.ResponseWriter {
	return crcWriter{w}
}

// setCRC32 sets crcHeader in h to body's checksum when w asks for it.
func setCRC32(w http.ResponseWriter, h http.Header, body []byte) {
	if _, ok := w.(crcWriter); ok {
		h[crcHeader] = []string{strconv.FormatUint(uint64(crc32.ChecksumIEEE(body)), 10)}
	}
}
