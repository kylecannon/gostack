package s3

import (
	"encoding/base64"
	"encoding/binary"
	"math/bits"
	"sync"
)

// crc64Matrix is a linear map over the 64 bits of a CRC register: row n is the
// image of bit n.
type crc64Matrix [64]uint64

// apply returns the map of vec.
func (m *crc64Matrix) apply(vec uint64) uint64 {
	var sum uint64

	for vec != 0 {
		n := bits.TrailingZeros64(vec)
		sum ^= m[n]
		vec &= vec - 1
	}

	return sum
}

// square returns the map applied twice.
func (m *crc64Matrix) square() *crc64Matrix {
	var sq crc64Matrix

	for n := range m {
		sq[n] = m.apply(m[n])
	}

	return &sq
}

// crc64ShiftOps[k] shifts a CRC-64/NVME register past 2^k zero bytes.
var crc64ShiftOps = sync.OnceValue(func() *[64]*crc64Matrix {
	// One zero bit: the register shifts right and, when a one falls out, the
	// polynomial is XORed in (zlib's crc32_combine, widened to 64 bits).
	var bit crc64Matrix

	bit[0] = crc64NVMEPolynomial

	row := uint64(1)
	for n := 1; n < 64; n++ {
		bit[n] = row
		row <<= 1
	}

	op := &bit
	for range 3 { // 1 bit -> 8 bits, one byte.
		op = op.square()
	}

	var ops [64]*crc64Matrix

	for k := range ops {
		ops[k] = op
		op = op.square()
	}

	return &ops
})

// combineCRC64NVME is the CRC-64/NVME of two bodies, given the CRC of each and
// the length of the second: the first's register moved past the second's
// length in zeros, then XORed with the second's CRC. The initial and final
// XORs cancel, so the values are the ones crc64 returns.
func combineCRC64NVME(crc1, crc2 uint64, len2 int64) uint64 {
	if len2 <= 0 {
		return crc1
	}

	ops := crc64ShiftOps()

	for k, n := 0, uint64(len2); n != 0; k, n = k+1, n>>1 {
		if n&1 != 0 {
			crc1 = ops[k].apply(crc1)
		}
	}

	return crc1 ^ crc2
}

// decodeCRC64 reads the wire form of a CRC64NVME, false when it is not one.
func decodeCRC64(value string) (uint64, bool) {
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(raw) != 8 {
		return 0, false
	}

	return binary.BigEndian.Uint64(raw), true
}
