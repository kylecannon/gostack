package awsjson_test

import (
	"hash/crc32"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/api/sqs"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/protocol/awsjson"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const crcHeader = "X-Amz-Crc32"

// Test_withCRC32 checks the X-Amz-Crc32 header: the decimal CRC32 (IEEE) of
// the exact body written, on a result and on an error, only for a writer
// marked by ServeCRC32.
func Test_withCRC32(t *testing.T) {
	out := &sqs.ReceiveMessageOutput{Messages: []sqs.Message{benchMessage(0)}}
	fail := &awserr.Error{Code: "ValidationException", Message: "bad", StatusCode: http.StatusBadRequest}

	tests := []struct {
		name  string
		write func(w http.ResponseWriter)
	}{
		{name: "result", write: func(w http.ResponseWriter) { awsjson.WriteResponse(w, "id", "1.0", out) }},
		{name: "empty result", write: func(w http.ResponseWriter) { awsjson.WriteResponse(w, "id", "1.0", nil) }},
		{name: "error", write: func(w http.ResponseWriter) {
			awsjson.WriteError(w, nil, "id", fail, awsjson.ErrorOptions{})
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			awsjson.ServeCRC32(rec, tt.write)

			require.NotEmpty(t, rec.Body.Bytes())
			assert.Equal(t, strconv.FormatUint(uint64(crc32.ChecksumIEEE(rec.Body.Bytes())), 10),
				rec.Header().Get(crcHeader))

			plain := httptest.NewRecorder()
			tt.write(plain)
			assert.Empty(t, plain.Header().Values(crcHeader), "an unmarked writer sends no checksum")
		})
	}

	rec := httptest.NewRecorder()
	awsjson.ServeCRC32(rec, func(w http.ResponseWriter) {
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		require.True(t, ok, "http.ResponseController reaches the writer underneath")
		assert.Same(t, rec, u.Unwrap())
	})
}

// discard is a ResponseWriter that keeps nothing, so a benchmark measures
// what awsjson does.
type discard struct{ h http.Header }

func (d *discard) Header() http.Header       { return d.h }
func (*discard) WriteHeader(int)             {}
func (*discard) Write(p []byte) (int, error) { return len(p), nil }

// BenchmarkWriteResponse measures a 200 response with and without the
// X-Amz-Crc32 header, marking the writer per response as DynamoDB does.
// Compare crc=on against crc=off with benchstat:
//
//	go test -run '^$' -bench 'WriteResponse' -count 6 ./internal/protocol/awsjson
func BenchmarkWriteResponse(b *testing.B) {
	big := benchMessage(0)
	body := strings.Repeat("x", 256<<10)
	big.Body = &body

	ten := &sqs.ReceiveMessageOutput{}
	for i := range 10 {
		ten.Messages = append(ten.Messages, benchMessage(i))
	}

	fixtures := []struct {
		name string
		out  any
	}{
		{name: "ReceiveMessage1", out: &sqs.ReceiveMessageOutput{Messages: []sqs.Message{benchMessage(0)}}},
		{name: "ReceiveMessage10", out: ten},
		{name: "Body256KiB", out: &sqs.ReceiveMessageOutput{Messages: []sqs.Message{big}}},
	}

	for _, f := range fixtures {
		for _, crc := range []bool{false, true} {
			b.Run(f.name+"/crc="+map[bool]string{false: "off", true: "on"}[crc], func(b *testing.B) {
				b.ReportAllocs()

				d := &discard{h: http.Header{}}
				write := func(w http.ResponseWriter) { awsjson.WriteResponse(w, "id", "1.0", f.out) }

				for b.Loop() {
					clear(d.h)

					if crc {
						awsjson.ServeCRC32(d, write)
					} else {
						write(d)
					}
				}
			})
		}
	}
}
