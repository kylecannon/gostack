package table

import (
	"bytes"
	"cmp"
	"crypto/sha1" //nolint:gosec // DynamoDB Local's partition order, not a security use
	"iter"
	"math"
	"math/big"
	"slices"
	"sort"
	"strings"
)

// Digest is where DynamoDB Local puts a partition: its "hashKey" column, the
// SHA-1 of the salt "LocalDdb" then the hash key value's bytes, which a Scan
// reads in ascending order (memcmp) and a parallel Scan splits into equal
// ranges. LocalDBUtils.getHashValue and generateSHA1 compute it.
type Digest [sha1.Size]byte

// digestSalt is LocalDBUtils.SALT.
const digestSalt = "LocalDdb"

// HashDigest is the Digest of the hash key value hash encodes, as
// value.KeyString writes it: a string's UTF-8 bytes, a binary's bytes, a
// number's LocalDBUtils.encodeBigDecimal bytes.
func HashDigest(hash string) Digest {
	var buf [128]byte

	b := append(buf[:0], digestSalt...)

	if hash != "" {
		switch hash[0] {
		case 'N':
			b = appendNumber(b, hash[1:])
		default:
			b = append(b, hash[1:]...)
		}
	}

	return sha1.Sum(b) //nolint:gosec // see Digest
}

// digested is a partition key with its digest, for sorting.
type digested struct {
	digest Digest
	hash   string
}

// digestOrder returns the n keys in Scan order, each digest computed once.
func digestOrder(keys iter.Seq[string], n int) []string {
	list := make([]digested, 0, n)
	for k := range keys {
		list = append(list, digested{digest: HashDigest(k), hash: k})
	}

	slices.SortFunc(list, func(a, b digested) int {
		return cmp.Or(bytes.Compare(a.digest[:], b.digest[:]), strings.Compare(a.hash, b.hash))
	})

	order := make([]string, len(list))
	for i := range list {
		order[i] = list[i].hash
	}

	return order
}

// searchHash returns the position of the first key of order, which is in Scan
// order, not before hash.
//
// It compares the strings with operators under sort.Search: the target of
// slices.BinarySearchFunc and the arguments of strings.Compare leak, which
// moves the caller's hash, built on its stack by value.KeyString, to the heap
// on every paged Scan.
func searchHash(order []string, hash string) int {
	d := HashDigest(hash)

	return sort.Search(len(order), func(i int) bool {
		dk := HashDigest(order[i])
		if c := bytes.Compare(dk[:], d[:]); c != 0 {
			return c > 0
		}

		return order[i] >= hash
	})
}

// valueKey is the bytes DynamoDB Local orders a global index's partitions by,
// as a string: the hash key value's own bytes for a string or binary, its
// encodeBigDecimal bytes for a number, which order as the numbers do. A global
// index Scan reads its partitions in that order, not by Digest (probed,
// verification/SQ-248/probe-digest*-localstack.txt).
func valueKey(hash string) string {
	if hash == "" {
		return ""
	}

	if hash[0] == 'N' {
		return string(appendNumber(nil, hash[1:]))
	}

	return hash[1:]
}

// valued is a partition key with its valueKey, for sorting.
type valued struct {
	key, hash string
}

// valueOrder returns the n keys of a global index in Scan order, each
// valueKey computed once.
func valueOrder(keys iter.Seq[string], n int) []string {
	list := make([]valued, 0, n)
	for k := range keys {
		list = append(list, valued{key: valueKey(k), hash: k})
	}

	slices.SortFunc(list, func(a, b valued) int {
		return cmp.Or(strings.Compare(a.key, b.key), strings.Compare(a.hash, b.hash))
	})

	order := make([]string, len(list))
	for i := range list {
		order[i] = list[i].hash
	}

	return order
}

// searchValue returns the position of the first key of order, which is a
// global index's Scan order, not before hash. It uses sort.Search for the
// reason searchHash does.
func searchValue(order []string, hash string) int {
	v := valueKey(hash)

	return sort.Search(len(order), func(i int) bool {
		if vk := valueKey(order[i]); vk != v {
			return vk > v
		}

		return order[i] >= hash
	})
}

// searchDigest returns the position of the first key of order, which is in
// Scan order, whose Digest is not below d.
func searchDigest(order []string, d Digest) int {
	first, _ := slices.BinarySearchFunc(order, d, func(k string, d Digest) int {
		dk := HashDigest(k)
		if c := bytes.Compare(dk[:], d[:]); c != 0 {
			return c
		}

		return 1 // equal digests are not below d
	})

	return first
}

// maxDigest is LocalDBUtils.MAX_HASH_KEY, the largest digest.
var maxDigest = new(big.Int).SetBytes(bytes.Repeat([]byte{math.MaxUint8}, sha1.Size))

// The bytes of encodeBigDecimal.
const (
	numberZero     = 0x80 // zero, alone
	numberExponent = 192  // the exponent byte of an exponent of 0
	numberPairs    = 2    // digits to a byte, so the exponent is in base 100
	numberDecimal  = 10   // a pair's first digit is its tens
	numberNegative = 101  // a negative pair is written as this less its value
	numberEnd      = 102  // ends a negative number of under numberShort pairs
	numberShort    = 20
)

// SegmentBounds returns the first and last digest of segment of a parallel
// Scan split into total segments, as ScanFunction's
// getSegmentBeginningHashKey and getSegmentEndHashKey compute them: total
// equal ranges of MAX_HASH_KEY/total digests, the last running to the end.
func SegmentBounds(segment, total uint32) (Digest, Digest) {
	width := new(big.Int).Div(maxDigest, big.NewInt(int64(total)))
	first := new(big.Int).Mul(width, big.NewInt(int64(segment)))

	last := maxDigest
	if segment+1 != total {
		last = new(big.Int).Sub(new(big.Int).Mul(width, big.NewInt(int64(segment)+1)), big.NewInt(1))
	}

	var lo, hi Digest

	first.FillBytes(lo[:])
	last.FillBytes(hi[:])

	return lo, hi
}

// appendNumber appends LocalDBUtils.encodeBigDecimal of the canonical number
// n: zero is the byte 0x80. Otherwise a byte of 192 plus half the base-100
// exponent, then the significant digits two to a byte, each pair as its value
// plus 1; a negative number inverts the exponent byte, writes each pair as 101
// less its value and, under 20 pairs, ends with 102.
func appendNumber(dst []byte, n string) []byte {
	negative := strings.HasPrefix(n, "-")
	n = strings.TrimPrefix(n, "-")

	whole, frac, _ := strings.Cut(n, ".")
	all := whole + frac

	first := strings.IndexFunc(all, func(r rune) bool { return r != '0' })
	if first < 0 {
		return append(dst, numberZero)
	}

	digits := strings.TrimRight(all[first:], "0")
	exp := len(whole) - first

	// The exponent is in base 100: an odd one takes a leading zero digit.
	pad := 0
	if exp%numberPairs != 0 {
		pad = 1
		exp++
	}

	pairs := (len(digits) + pad + 1) / numberPairs

	head := byte(numberExponent + exp/numberPairs) //nolint:gosec // Java's (byte) cast: the low 8 bits
	if negative {
		head = ^head
	}

	dst = append(dst, head)

	for j := range len(digits) + pad {
		d := byte(0)
		if j >= pad {
			d = digits[j-pad] - '0'
		}

		if j%numberPairs == 0 {
			dst = append(dst, d*numberDecimal)
		} else {
			dst[len(dst)-1] += d
		}

		if j%numberPairs == 1 || j == len(digits)+pad-1 {
			if negative {
				dst[len(dst)-1] = numberNegative - dst[len(dst)-1]
			} else {
				dst[len(dst)-1]++
			}
		}
	}

	if negative && pairs < numberShort {
		dst = append(dst, numberEnd)
	}

	return dst
}
