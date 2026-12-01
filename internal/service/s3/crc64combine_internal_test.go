package s3

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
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
	return wireSum(crc64.Checksum(data, crc64NVMETable))
}

func wireSum(sum uint64) string {
	return base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint64(nil, sum))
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

// TestCopyBlobsCRC64NVMEUsesTheKeptCRC: a part's kept CRC is used as given, not
// hashed again, whether the part's own algorithm is CRC64NVME or it was sent
// without one; a part under another algorithm is hashed even when it carries a
// default CRC. Each kept value is one the body does not have, so a branch that
// stopped reading it, or read the wrong field, gives another total.
func TestCopyBlobsCRC64NVMEUsesTheKeptCRC(t *testing.T) {
	bodies := [][]byte{[]byte("first part"), []byte("second"), []byte("third body")}
	const sentinelA, sentinelB, sentinelC = 0x0123456789abcdef, 0xfedcba9876543210, 0x1111111111111111

	parts := []*Part{
		{ChecksumAlgorithm: algorithmCRC64NVME, ChecksumValue: wireSum(sentinelA)},
		{BodyCRC64NVME: wireSum(sentinelB)},
		{ChecksumAlgorithm: algorithmCRC32, ChecksumValue: "AAAAAA==", BodyCRC64NVME: wireSum(sentinelC)},
	}

	readers := make([]io.ReadSeekCloser, len(bodies))
	for i, body := range bodies {
		readers[i] = nopSeekCloser{bytes.NewReader(body)}
	}

	var out bytes.Buffer

	got, err := copyBlobsCRC64NVME(&out, readers, parts)
	require.NoError(t, err)

	want := combineCRC64NVME(sentinelA, sentinelB, int64(len(bodies[1])))
	want = combineCRC64NVME(want, crc64.Checksum(bodies[2], crc64NVMETable), int64(len(bodies[2])))
	assert.Equal(t, want, got)
	assert.Equal(t, bytes.Join(bodies, nil), out.Bytes())
}
