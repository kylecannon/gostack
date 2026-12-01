package s3

import (
	"fmt"
	"testing"
)

// BenchmarkCombineCRC64NVME folds the CRCs of the parts of a 64 MiB object into
// its CRC, over 2, 8 and 13 parts (every part but the last 5 MiB at least).
// The work is a few matrix applications per part, 46 ns to 0.8 us an operation
// (the slowest of three runs at 500 ms, on a darwin/arm64 laptop).
func BenchmarkCombineCRC64NVME(b *testing.B) {
	const objectSize = 64 << 20

	for _, count := range []int{2, 8, 13} {
		per := max(objectSize/count, 5<<20)
		lengths := make([]int64, count)
		crcs := make([]uint64, count)

		for i := range lengths {
			lengths[i] = int64(per)
			crcs[i] = uint64(i+1) * 0x9e3779b97f4a7c15 // dense, so every matrix row is used
		}

		lengths[count-1] = objectSize - int64(per)*int64(count-1)

		b.Run(fmt.Sprintf("size=64MiB/parts=%d", count), func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				sum := crcs[0]
				for i := 1; i < count; i++ {
					sum = combineCRC64NVME(sum, crcs[i], lengths[i])
				}

				benchSum = sum
			}
		})
	}
}

// benchSum keeps the combine from being optimised away.
var benchSum uint64
