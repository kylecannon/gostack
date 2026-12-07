// Package checksum computes the flexible checksums of S3 and the AWS SDKs:
// the hash of each algorithm by its name in the API, and the wire form of a
// sum.
package checksum

import (
	"crypto/sha1" //nolint:gosec // SHA1 is an integrity check the client picks, not a security use.
	"crypto/sha256"
	"encoding/base64"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"strings"
)

// The algorithms, by their names in the API.
const (
	CRC32     = "CRC32"
	CRC32C    = "CRC32C"
	CRC64NVME = "CRC64NVME"
	SHA1      = "SHA1"
	SHA256    = "SHA256"
)

// CRC64NVMEPolynomial is the CRC-64/NVME polynomial 0xad93d23594c93659 in the
// bit-reversed form hash/crc64 takes. crc64 starts from and ends with all
// ones, as CRC-64/NVME does.
const CRC64NVMEPolynomial = 0x9a6c9329ac4bc9b5

var (
	crc32cTable = crc32.MakeTable(crc32.Castagnoli)

	// CRC64NVMETable is the table of CRC64NVMEPolynomial.
	CRC64NVMETable = crc64.MakeTable(CRC64NVMEPolynomial)
)

// New returns the hash of algorithm, whose name is matched without regard to
// case, as botocore lowers it; nil for an algorithm it does not know.
func New(algorithm string) hash.Hash {
	switch strings.ToUpper(algorithm) {
	case CRC32:
		return crc32.NewIEEE()
	case CRC32C:
		return crc32.New(crc32cTable)
	case CRC64NVME:
		return crc64.New(CRC64NVMETable)
	case SHA1:
		return sha1.New() //nolint:gosec // see the import.
	case SHA256:
		return sha256.New()
	default:
		return nil
	}
}

// Encode is the wire form of a sum: base64 of its big-endian bytes.
func Encode(h hash.Hash) string {
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}
