package protocol_test

import (
	"bytes"
	"strconv"
	"testing"

	"github.com/kylecannon/gostack/internal/protocol"
)

// BenchmarkReadBody reads a body that states its length, at sizes within the
// first buffer, within the stated-length buffer past it, and past both. Each
// cell is under 1 ms.
func BenchmarkReadBody(b *testing.B) {
	for _, size := range []int{4 << 10, 64 << 10, 100 << 10, 1 << 20} {
		body := bytes.Repeat([]byte("x"), size)

		b.Run("size="+strconv.Itoa(size>>10)+"KiB", func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()

			for b.Loop() {
				got, err := protocol.ReadBody(bytes.NewReader(body), int64(size))
				if err != nil || len(got) != size {
					b.Fatal("short read", len(got), err)
				}
			}
		})
	}
}
