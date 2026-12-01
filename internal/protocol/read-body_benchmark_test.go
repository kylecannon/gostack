package protocol_test

import (
	"bytes"
	"strconv"
	"testing"

	"github.com/kylecannon/gostack/internal/protocol"
)

// BenchmarkReadBody reads a body that states its length: under 1 KiB, within
// the one buffer a stated length under 128 KiB gets (64 KiB, 100 KiB), past it
// (1 MiB), and at the default cap (16 MiB). On an M1 Max at load average 29,
// the slowest of three runs at -benchtime=500ms took 0.35 us at 512 B, 24 us at
// 64 KiB, 15 us at 100 KiB, 0.40 ms at 1 MiB and 2.3 ms at 16 MiB, so no cell
// is left out; the gate's runners decide.
func BenchmarkReadBody(b *testing.B) {
	for _, size := range []int{512, 64 << 10, 100 << 10, 1 << 20, 16 << 20} {
		body := bytes.Repeat([]byte("x"), size)

		b.Run("payload="+payloadName(size), func(b *testing.B) {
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

// payloadName is size as the repo's payload axis writes it: 512B, 64KiB, 1MiB.
func payloadName(size int) string {
	switch {
	case size >= 1<<20 && size%(1<<20) == 0:
		return strconv.Itoa(size>>20) + "MiB"
	case size >= 1<<10 && size%(1<<10) == 0:
		return strconv.Itoa(size>>10) + "KiB"
	default:
		return strconv.Itoa(size) + "B"
	}
}
