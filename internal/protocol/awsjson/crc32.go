package awsjson

import (
	"hash/crc32"
	"net/http"
	"strconv"
	"sync"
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

// crcWriters reuses the marks, so a response pays no allocation for its own.
var crcWriters = sync.Pool{New: func() any { return new(crcWriter) }}

// ServeCRC32 calls serve with w marked so that WriteResponse and WriteError
// send the X-Amz-Crc32 header over the body they write. A service whose
// clients expect it, DynamoDB, serves its requests through it. The marked
// writer is reused once serve returns, so serve must not keep it.
func ServeCRC32(w http.ResponseWriter, serve func(http.ResponseWriter)) {
	c, _ := crcWriters.Get().(*crcWriter)
	c.ResponseWriter = w

	serve(c)

	c.ResponseWriter = nil
	crcWriters.Put(c)
}

// wantsCRC32 reports whether w was marked by ServeCRC32.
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
