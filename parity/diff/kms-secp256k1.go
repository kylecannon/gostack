package main

import (
	"bytes"
	"encoding/asn1"
	"math/big"
)

// secp256k1 is read and checked here with math/big: the standard library has
// no secp256k1, and the module's secp256k1 dependency is for
// internal/service/kms alone. The harness only verifies, so nothing here needs
// to run in constant time.

// The curve y² = x³ + 7 over the field of p, of order n with base point G
// (SEC 2, 2.4.1).
var (
	k1P  = hexInt("fffffffffffffffffffffffffffffffffffffffffffffffffffffffefffffc2f")
	k1N  = hexInt("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141")
	k1Gx = hexInt("79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	k1Gy = hexInt("483ada7726a3c4655da4fbfc0e1108a8fd17b448a68554199c47d08ffb10d4b8")
	k1B  = big.NewInt(k1BValue)
)

// The numbers of the arithmetic: b in y² = x³ + b, the powers, the base of
// the curve's constants, and the shift that is a division by 4, since p is 3
// mod 4 and a square root of c is c^((p+1)/4).
const (
	k1BValue     = 7
	squared      = 2
	cubed        = 3
	hexBase      = 16
	quarterShift = 2
)

// k1Size is the length of a secp256k1 coordinate.
const k1Size = 32

// The first byte of an SEC 1 point: uncompressed, or compressed with an even
// or odd y.
const (
	pointUncompressed = 4
	pointEven         = 2
	pointOdd          = 3
)

func hexInt(s string) *big.Int {
	v, ok := new(big.Int).SetString(s, hexBase)
	if !ok {
		panic("not hex: " + s)
	}

	return v
}

// k1Point is a point of secp256k1; a nil X is the point at infinity.
type k1Point struct{ X, Y *big.Int }

// ecdsaSig is an ECDSA signature in DER.
type ecdsaSig struct{ R, S *big.Int }

// parseK1Point reads an SEC 1 point, compressed or not, and answers false for
// one that is not on the curve.
func parseK1Point(b []byte) (k1Point, bool) {
	switch {
	case len(b) == 1+2*k1Size && b[0] == pointUncompressed:
		p := k1Point{new(big.Int).SetBytes(b[1 : 1+k1Size]), new(big.Int).SetBytes(b[1+k1Size:])}

		return p, onK1(p)
	case len(b) == 1+k1Size && (b[0] == pointEven || b[0] == pointOdd):
		x := new(big.Int).SetBytes(b[1:])
		// y is a square root of x³ + 7: (x³ + 7)^((p+1)/4).
		y := new(big.Int).Exp(k1Right(x), new(big.Int).Rsh(new(big.Int).Add(k1P, big.NewInt(1)), quarterShift), k1P)

		if y.Bit(0) != uint(b[0]-pointEven) {
			y.Sub(k1P, y)
		}

		p := k1Point{x, y}

		return p, onK1(p)
	default:
		return k1Point{}, false
	}
}

// k1Right is x³ + 7 mod p.
func k1Right(x *big.Int) *big.Int {
	r := new(big.Int).Exp(x, big.NewInt(cubed), k1P)
	r.Add(r, k1B)

	return r.Mod(r, k1P)
}

func onK1(p k1Point) bool {
	if p.X.Cmp(k1P) >= 0 || p.Y.Cmp(k1P) >= 0 {
		return false
	}

	return new(big.Int).Exp(p.Y, big.NewInt(squared), k1P).Cmp(k1Right(p.X)) == 0
}

// k1Add is a + b in affine coordinates.
func k1Add(a, b k1Point) k1Point {
	switch {
	case a.X == nil:
		return b
	case b.X == nil:
		return a
	}

	var slope *big.Int

	if a.X.Cmp(b.X) == 0 {
		sum := new(big.Int).Add(a.Y, b.Y)
		if sum.Mod(sum, k1P).Sign() == 0 {
			return k1Point{}
		}

		// (3x²) / (2y)
		num := new(big.Int).Mul(a.X, a.X)
		num.Mul(num, big.NewInt(cubed))
		den := new(big.Int).Lsh(a.Y, 1)
		slope = num.Mul(num, den.ModInverse(den.Mod(den, k1P), k1P))
	} else {
		num := new(big.Int).Sub(b.Y, a.Y)
		den := new(big.Int).Sub(b.X, a.X)
		slope = num.Mul(num, den.ModInverse(den.Mod(den, k1P), k1P))
	}

	slope.Mod(slope, k1P)

	x := new(big.Int).Mul(slope, slope)
	x.Sub(x, a.X).Sub(x, b.X).Mod(x, k1P)

	y := new(big.Int).Sub(a.X, x)
	y.Mul(y, slope).Sub(y, a.Y).Mod(y, k1P)

	return k1Point{x, y}
}

// k1Mul is k·p by double and add.
func k1Mul(p k1Point, k *big.Int) k1Point {
	var out k1Point

	for i := k.BitLen() - 1; i >= 0; i-- {
		out = k1Add(out, out)
		if k.Bit(i) == 1 {
			out = k1Add(out, p)
		}
	}

	return out
}

// verifyK1 reports whether sig, an ECDSA signature in DER, signs digest under
// pub (SEC 1, 4.1.4). A digest longer than n is cut to its leftmost bits.
// Anything but the two INTEGERs is refused, as ecdsa.VerifyASN1 refuses it:
// encoding/asn1 skips an element after S inside the SEQUENCE, so sig must be
// what its two values marshal to.
func verifyK1(pub k1Point, digest, sig []byte) bool {
	var s ecdsaSig

	rest, err := asn1.Unmarshal(sig, &s)
	if err != nil || len(rest) != 0 || !inK1Range(s.R) || !inK1Range(s.S) {
		return false
	}

	der, err := asn1.Marshal(s)
	if err != nil || !bytes.Equal(der, sig) {
		return false
	}

	if len(digest) > k1Size {
		digest = digest[:k1Size]
	}

	e := new(big.Int).SetBytes(digest)
	w := new(big.Int).ModInverse(s.S, k1N)
	u1 := new(big.Int).Mul(e, w)
	u2 := new(big.Int).Mul(s.R, w)

	x := k1Add(k1Mul(k1Point{k1Gx, k1Gy}, u1.Mod(u1, k1N)), k1Mul(pub, u2.Mod(u2, k1N)))

	return x.X != nil && new(big.Int).Mod(x.X, k1N).Cmp(s.R) == 0
}

// inK1Range reports whether v is from 1 to n-1.
func inK1Range(v *big.Int) bool {
	return v != nil && v.Sign() > 0 && v.Cmp(k1N) < 0
}
