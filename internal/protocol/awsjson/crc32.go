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
func (c *crcWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// MarkCRC32 returns w marked so that WriteResponse and WriteError send the
// X-Amz-Crc32 header over the body they write. A service whose clients expect
// it, DynamoDB, answers each request on a marked writer. The mark is one
// small allocation, which costs less per request than a pooled mark behind a
// callback.
func MarkCRC32(w http.ResponseWriter) http.ResponseWriter {
	return &crcWriter{ResponseWriter: w}
}

// wantsCRC32 reports whether w was marked by MarkCRC32.
func wantsCRC32(w http.ResponseWriter) bool {
	_, ok := w.(*crcWriter)

	return ok
}

// setCRC32 sets crcHeader in h to body's checksum, in slot: a one-value slice
// of the response's header values, so the header costs no slice of its own.
func setCRC32(h http.Header, slot []string, body []byte) {
	slot[0] = strconv.FormatUint(uint64(crc32.ChecksumIEEE(body)), 10)
	h[crcHeader] = slot
}
