package eventstream_test

import (
	"bytes"
	"testing"

	"github.com/kylecannon/gostack/internal/protocol/eventstream"
)

// BenchmarkAppendEvent encodes one event message and BenchmarkDecode reads
// it back, across the payload axis: small, about 64 KiB, and Lambda's
// largest response, 6 MB, which a streamed invoke sends as one chunk.
func BenchmarkAppendEvent(b *testing.B) {
	for _, s := range payloadSizes {
		b.Run("payload="+s.name, func(b *testing.B) {
			payload := bytes.Repeat([]byte("x"), s.size)
			buf := make([]byte, 0, s.size+256)

			b.SetBytes(int64(s.size))
			b.ReportAllocs()

			for b.Loop() {
				var err error

				buf, err = eventstream.AppendEvent(buf[:0], "PayloadChunk", "application/octet-stream", payload)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkDecode(b *testing.B) {
	for _, s := range payloadSizes {
		b.Run("payload="+s.name, func(b *testing.B) {
			stream, err := eventstream.AppendEvent(nil, "PayloadChunk", "application/octet-stream",
				bytes.Repeat([]byte("x"), s.size))
			if err != nil {
				b.Fatal(err)
			}

			b.SetBytes(int64(s.size))
			b.ReportAllocs()

			for b.Loop() {
				_, err = eventstream.Decode(bytes.NewReader(stream))
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// payloadSizes is the payload axis of the benchmarks.
var payloadSizes = []struct {
	name string
	size int
}{{"1KiB", 1 << 10}, {"64KiB", 64 << 10}, {"6MB", 6 << 20}}
