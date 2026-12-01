package s3

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"hash/crc64"
	"io"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type nopSeekCloser struct{ *bytes.Reader }

func (nopSeekCloser) Close() error { return nil }

func wireCRC64(data []byte) string {
	return base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint64(nil, crc64.Checksum(data, crc64NVMETable)))
}

func randomParts(rng *rand.Rand, sizes []int) [][]byte {
	parts := make([][]byte, len(sizes))
	for i, n := range sizes {
		parts[i] = make([]byte, n)
		for j := range parts[i] {
			parts[i][j] = byte(rng.Uint32())
		}
	}

	return parts
}

var combineSizeSets = [][]int{
	{0},
	{1},
	{0, 1, 0, 1},
	{1, 2, 3, 5, 8, 13},
	{5 << 20, 5 << 20, 1},
	{5 << 20, 0, 5<<20 + 7, 100},
	{4096, 4097, 63, 64, 65},
}

// TestCombineCRC64NVMEEqualsTheCRCOfTheConcatenation: combining the parts' CRCs
// gives what crc64 gives over the joined bytes, for empty, one-byte and 5 MiB
// parts alike.
func TestCombineCRC64NVMEEqualsTheCRCOfTheConcatenation(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))

	for _, sizes := range combineSizeSets {
		parts := randomParts(rng, sizes)

		var (
			joined []byte
			total  uint64
		)

		for i, part := range parts {
			joined = append(joined, part...)

			crc := crc64.Checksum(part, crc64NVMETable)
			if i == 0 {
				total = crc
			} else {
				total = combineCRC64NVME(total, crc, int64(len(part)))
			}
		}

		assert.Equal(t, crc64.Checksum(joined, crc64NVMETable), total, "sizes %v", sizes)
	}

	for range 200 {
		sizes := make([]int, 1+rng.IntN(8))
		for i := range sizes {
			sizes[i] = rng.IntN(3000)
		}

		parts := randomParts(rng, sizes)
		joined := bytes.Join(parts, nil)
		total := crc64.Checksum(parts[0], crc64NVMETable)

		for _, part := range parts[1:] {
			total = combineCRC64NVME(total, crc64.Checksum(part, crc64NVMETable), int64(len(part)))
		}

		assert.Equal(t, crc64.Checksum(joined, crc64NVMETable), total, "sizes %v", sizes)
	}
}

// TestCopyBlobsCRC64NVMEHashesAPartWithoutAStoredCRC: a part with no CRC64NVME
// kept, one stored under a CRC32 algorithm, and one kept all yield the CRC of
// the whole body, and the body is copied whole.
func TestCopyBlobsCRC64NVMEHashesAPartWithoutAStoredCRC(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	bodies := randomParts(rng, []int{5 << 20, 17, 0, 5 << 20, 1})
	stored := func(body []byte) *Part {
		return &Part{ChecksumAlgorithm: algorithmCRC64NVME, ChecksumValue: wireCRC64(body)}
	}

	tests := []struct {
		name  string
		parts []*Part
	}{
		{"all stored", []*Part{
			stored(bodies[0]), stored(bodies[1]), stored(bodies[2]), stored(bodies[3]), stored(bodies[4]),
		}},
		{"default part kept", []*Part{
			{BodyCRC64NVME: wireCRC64(bodies[0])}, stored(bodies[1]), stored(bodies[2]), stored(bodies[3]), stored(bodies[4]),
		}},
		{"none stored", []*Part{{}, {}, {}, {}, {}}},
		{"mixed", []*Part{
			stored(bodies[0]), {}, {ChecksumAlgorithm: algorithmCRC32, ChecksumValue: "AAAAAA=="}, {}, stored(bodies[4]),
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			readers := make([]io.ReadSeekCloser, len(bodies))
			for i, body := range bodies {
				readers[i] = nopSeekCloser{bytes.NewReader(body)}
			}

			var out bytes.Buffer

			got, err := copyBlobsCRC64NVME(&out, readers, tt.parts)
			require.NoError(t, err)

			want := bytes.Join(bodies, nil)
			assert.Equal(t, want, out.Bytes())
			assert.Equal(t, crc64.Checksum(want, crc64NVMETable), got)
		})
	}
}

// BenchmarkCombineCRC64NVME folds the CRCs of the parts of a 64 MiB object into
// its CRC, over 2, 8 and 13 parts (every part but the last 5 MiB at least).
// The work is a few matrix applications per part, 15 ns to 0.7 us an operation.
func BenchmarkCombineCRC64NVME(b *testing.B) {
	const objectSize = 64 << 20

	for _, count := range []int{2, 8, 13} {
		per := max(objectSize/count, 5<<20)
		lengths := make([]int64, count)
		crcs := make([]uint64, count)

		for i := range lengths {
			lengths[i] = int64(per)
			crcs[i] = uint64(i)*0x9e3779b97f4a7c15 + 1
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
