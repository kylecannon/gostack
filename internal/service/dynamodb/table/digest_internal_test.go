package table

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"math/big"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_HashDigest checks the digest against DynamoDB Local's on the
// LocalStack image (verification/SQ-248): a Scan of string keys a, b, p, q
// reads q, b, p, a, and the first of two segments holds q and b.
func Test_HashDigest(t *testing.T) {
	prefixes := map[string]string{"Sa": "ff7ab1ad", "Sb": "597fb062", "Sp": "e8c5cca1", "Sq": "1b532347"}
	for hash, want := range prefixes {
		d := HashDigest(hash)
		assert.Equal(t, want, hex.EncodeToString(d[:4]), hash)
	}

	parts := map[string]struct{}{"Sa": {}, "Sb": {}, "Sp": {}, "Sq": {}}
	order := digestOrder(func(yield func(string) bool) {
		for k := range parts {
			if !yield(k) {
				return
			}
		}
	}, len(parts))
	assert.Equal(t, []string{"Sq", "Sb", "Sp", "Sa"}, hashes(order))

	assert.Equal(t, 1, searchHash(order, "Sb"))

	first, last := SegmentBounds(0, 2)
	assert.Equal(t, 0, searchDigest(order, first))
	assert.Equal(t, 2, searchDigest(order, nextDigest(last)), "segment 0 of 2 holds q and b")

	// Binary keys hash their raw bytes, as a string key does its UTF-8.
	assert.Equal(t, HashDigest("Sab"), HashDigest("Bab"))
}

// hashes is the keys of order, in order.
func hashes(order []orderKey) []string {
	out := make([]string, len(order))
	for i := range order {
		out[i] = order[i].hash
	}

	return out
}

// Test_digestOrder_lead checks the compact order against a sort by whole
// digests, and the searches against each key's position, over keys of every
// type; a probe that lands on its own key compares whole digests. Then it
// sets every lead equal, so each comparison of the sort goes to the whole
// digest, and checks the same order again.
func Test_digestOrder_lead(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	set := map[string]struct{}{}

	for len(set) < 5000 {
		n := rng.IntN(1 << 20)
		switch rng.IntN(3) {
		case 0:
			set["S"+strconv.Itoa(n)] = struct{}{}
		case 1:
			set["N"+strconv.Itoa(n-1<<19)] = struct{}{}
		default:
			set["B"+string([]byte{byte(n), byte(n >> 8), byte(n >> 16)})] = struct{}{}
		}
	}

	want := make([]string, 0, len(set))
	for k := range set {
		want = append(want, k)
	}

	slices.SortFunc(want, func(a, b string) int {
		da, db := HashDigest(a), HashDigest(b)

		return cmp.Or(bytes.Compare(da[:], db[:]), strings.Compare(a, b))
	})

	check := func(t *testing.T, order []orderKey) {
		t.Helper()

		require.Equal(t, want, hashes(order))

		for i, k := range want {
			if searchHash(order, k) != i {
				t.Fatalf("searchHash %q: got %d, want %d", k, searchHash(order, k), i)
			}

			if searchDigest(order, HashDigest(k)) != i {
				t.Fatalf("searchDigest %q: got %d, want %d", k, searchDigest(order, HashDigest(k)), i)
			}
		}
	}

	order := digestOrder(func(yield func(string) bool) {
		for k := range set {
			if !yield(k) {
				return
			}
		}
	}, len(set))
	check(t, order)

	t.Run("equal leads", func(t *testing.T) {
		tied := make([]orderKey, len(order))
		for i, j := range rng.Perm(len(order)) {
			tied[i] = orderKey{hash: order[j].hash}
		}

		slices.SortFunc(tied, func(a, b orderKey) int { return compareDigested(&a, &b) })
		assert.Equal(t, want, hashes(tied))
	})
}

func nextDigest(d Digest) Digest {
	n := new(big.Int).Add(new(big.Int).SetBytes(d[:]), big.NewInt(1))

	var out Digest

	n.FillBytes(out[:])

	return out
}

// Test_SegmentBounds checks ScanFunction's split: equal ranges of
// MAX_HASH_KEY/total, adjacent, the last ending at the largest digest.
func Test_SegmentBounds(t *testing.T) {
	for _, total := range []uint32{1, 2, 3, 7, 1000000} {
		var prev Digest

		segments := slices.Compact([]uint32{0, 1, total / 2, total - 1})
		for _, segment := range segments {
			if segment >= total {
				continue
			}

			first, last := SegmentBounds(segment, total)
			require.LessOrEqual(t, bytes.Compare(first[:], last[:]), 0)

			if segment == 0 {
				assert.Equal(t, Digest{}, first)
			}

			if segment == 1 {
				assert.Equal(t, nextDigest(prev), first, "segments are adjacent")
			}

			if segment == total-1 {
				assert.Equal(t, bytes.Repeat([]byte{0xff}, len(last)), last[:])
			}

			prev = last
		}
	}
}

// Test_appendNumber checks LocalDBUtils.encodeBigDecimal on hand-derived
// values and that its bytes order as the numbers do.
func Test_appendNumber(t *testing.T) {
	encodings := map[string][]byte{
		"0":      {0x80},
		"1":      {193, 2},
		"10":     {193, 11},
		"1200":   {194, 13},
		"123.45": {194, 2, 24, 46},
		"0.05":   {192, 6},
		"0.5":    {192, 51},
		"-1":     {62, 100, 102},
		"-1.5":   {62, 100, 51, 102},
	}
	for n, want := range encodings {
		assert.Equal(t, want, appendNumber(nil, n), n)
	}

	ordered := []string{
		"-1000", "-12.5", "-10", "-2", "-1.5", "-1", "-0.5", "-0.05", "0",
		"0.0001", "0.05", "0.5", "1", "1.5", "2", "10", "12.5", "99", "100", "1000", "123456789012345678901234567890",
	}

	encoded := make([][]byte, len(ordered))
	for i, n := range ordered {
		encoded[i] = appendNumber(nil, n)
	}

	assert.True(t, slices.IsSortedFunc(encoded, bytes.Compare), "the encoding orders as the numbers do")
}

// Test_valueOrder checks a global index's partition order against the
// LocalStack image (verification/SQ-248/probe-digest-localstack.txt): numbers
// as numbers, strings and binaries by their bytes, unsigned.
func Test_valueOrder(t *testing.T) {
	order := func(keys ...string) []string {
		ordered := valueOrder(slices.Values(keys), len(keys))
		got := hashes(ordered)

		for _, k := range keys {
			assert.Equal(t, slices.Index(got, k), searchValue(ordered, k), "searchValue %q", k)
		}

		return got
	}

	assert.Equal(t, []string{"N-1", "N0", "N1", "N3.14", "N7", "N10", "N100", "N100000"},
		order("N100", "N3.14", "N0", "N100000", "N-1", "N10", "N7", "N1"))
	assert.Equal(t, []string{"Sa", "Sb", "Sc", "Shh", "Sm", "Sp", "Sq", "Sz"},
		order("Sq", "Sz", "Sa", "Shh", "Sp", "Sm", "Sc", "Sb"))
	assert.Equal(t, []string{"B\x00", "B\x01", "B\x7f", "B\x80", "B\xff"},
		order("B\xff", "B\x80", "B\x00", "B\x7f", "B\x01"))
}
