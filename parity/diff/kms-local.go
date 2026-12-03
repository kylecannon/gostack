package main

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1" //nolint:gosec // RSAES_OAEP_SHA_1 names SHA-1
	"crypto/sha256"
	_ "crypto/sha512" // crypto.SHA384 and crypto.SHA512
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"errors"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/kms/types"
)

// What the harness checks on one side's raw answers with the standard
// library: a signature against the side's own GetPublicKey answer, a shared
// secret against the side's public key, and the key material a case imports,
// wrapped as GetParametersForImport asks. Each outcome is recorded as a fact.

// The outcomes of a local check.
const (
	verifies     = "verifies"
	notVerified  = "does not verify"
	noSignature  = "no signature"
	noPublicKey  = "no public key"
	badPublicKey = "public key does not parse"
	matches      = "matches"
	differs      = "differs"
)

// oidSECGK1 names the secp256k1 curve in a SubjectPublicKeyInfo, which
// crypto/x509 does not parse.
var oidSECGK1 = asn1.ObjectIdentifier{1, 3, 132, 0, 10}

// errNoPublicKey is a DER SubjectPublicKeyInfo crypto/x509 and the secp256k1
// reader both refuse.
var errNoPublicKey = errors.New("not a public key the harness reads")

// signingHash is the hash a signing algorithm names.
func signingHash(alg types.SigningAlgorithmSpec) crypto.Hash {
	switch {
	case strings.HasSuffix(string(alg), "SHA_384"):
		return crypto.SHA384
	case strings.HasSuffix(string(alg), "SHA_512"):
		return crypto.SHA512
	default:
		return crypto.SHA256
	}
}

// digestOf is the digest a Sign of msg as kind signs: msg itself for DIGEST,
// its hash under alg otherwise.
func digestOf(alg types.SigningAlgorithmSpec, kind types.MessageType, msg []byte) []byte {
	if kind == types.MessageTypeDigest {
		return msg
	}

	h := signingHash(alg).New()
	h.Write(msg)

	return h.Sum(nil)
}

// parsePublicKey reads a DER SubjectPublicKeyInfo as GetPublicKey answers
// it: an RSA or NIST curve key through crypto/x509, a secp256k1 key by hand.
func parsePublicKey(der []byte) (any, error) {
	pub, err := x509.ParsePKIXPublicKey(der)
	if err == nil {
		return pub, nil
	}

	var spki struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}

	rest, err := asn1.Unmarshal(der, &spki)
	if err != nil || len(rest) != 0 {
		return nil, errNoPublicKey
	}

	var curve asn1.ObjectIdentifier

	_, err = asn1.Unmarshal(spki.Algorithm.Parameters.FullBytes, &curve)
	if err != nil || !curve.Equal(oidSECGK1) {
		return nil, errNoPublicKey
	}

	k, ok := parseK1Point(spki.PublicKey.RightAlign())
	if !ok {
		return nil, errNoPublicKey
	}

	return k, nil
}

// verifyLocally checks sig, a Sign answer for msg as kind under alg, against
// pub, the side's GetPublicKey answer, strictly by the scheme alg names:
// RSASSA-PSS with a salt as long as the hash, PKCS #1 v1.5, or ECDSA in DER.
// A signature in another scheme does not verify.
func verifyLocally(pub []byte, alg types.SigningAlgorithmSpec, kind types.MessageType, msg, sig []byte) string {
	switch {
	case len(sig) == 0:
		return noSignature
	case len(pub) == 0:
		return noPublicKey
	}

	key, err := parsePublicKey(pub)
	if err != nil {
		return badPublicKey
	}

	digest := digestOf(alg, kind, msg)

	var ok bool

	switch k := key.(type) {
	case *rsa.PublicKey:
		h := signingHash(alg)

		switch {
		case strings.HasPrefix(string(alg), "RSASSA_PSS_"):
			ok = rsa.VerifyPSS(k, h, digest, sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: h}) == nil
		case strings.HasPrefix(string(alg), "RSASSA_PKCS1_V1_5_"):
			ok = rsa.VerifyPKCS1v15(k, h, digest, sig) == nil
		default:
		}
	case *ecdsa.PublicKey:
		ok = strings.HasPrefix(string(alg), "ECDSA_") && ecdsa.VerifyASN1(k, digest, sig)
	case k1Point:
		ok = strings.HasPrefix(string(alg), "ECDSA_") && verifyK1(k, digest, sig)
	default:
	}

	if ok {
		return verifies
	}

	return notVerified
}

// agreesLocally answers whether secret, a DeriveSharedSecret answer, is the
// ECDH secret of peer, the private key whose public key the call sent, and
// pub, the side's GetPublicKey answer.
func agreesLocally(peer *ecdh.PrivateKey, pub, secret []byte) string {
	switch {
	case len(secret) == 0:
		return "no secret"
	case len(pub) == 0:
		return noPublicKey
	}

	key, err := parsePublicKey(pub)

	ec, ok := key.(*ecdsa.PublicKey)
	if err != nil || !ok {
		return badPublicKey
	}

	theirs, err := ec.ECDH()
	if err != nil {
		return badPublicKey
	}

	want, err := peer.ECDH(theirs)
	if err != nil {
		return "the curves differ"
	}

	if bytes.Equal(want, secret) {
		return matches
	}

	return differs
}

// oaepEncrypt seals plaintext under pub, a GetPublicKey answer, with
// RSAES-OAEP and the hash alg names, as a client encrypts offline. It
// answers nil when pub is no RSA key, so the Decrypt that sends it is refused
// on that side.
func oaepEncrypt(pub []byte, alg types.EncryptionAlgorithmSpec, plaintext []byte) []byte {
	key, err := parsePublicKey(pub)

	k, ok := key.(*rsa.PublicKey)
	if err != nil || !ok {
		return nil
	}

	h := sha256.New()
	if alg == types.EncryptionAlgorithmSpecRsaesOaepSha1 {
		h = sha1.New() //nolint:gosec // RSAES_OAEP_SHA_1 names SHA-1
	}

	out, err := rsa.EncryptOAEP(h, rand.Reader, k, plaintext, nil)
	if err != nil {
		return nil
	}

	return out
}

// wrapMaterial wraps material for ImportKeyMaterial under pub, the RSA
// wrapping key GetParametersForImport answered, as alg names: RSAES-OAEP with
// SHA-256, or RSA_AES_KEY_WRAP_SHA_256, an AES key sealed so and the material
// wrapped under it with RFC 5649 key wrap with padding, for material longer
// than OAEP takes. It answers nil when pub is no RSA key.
func wrapMaterial(pub []byte, alg types.AlgorithmSpec, material []byte) []byte {
	key, err := parsePublicKey(pub)

	k, ok := key.(*rsa.PublicKey)
	if err != nil || !ok {
		return nil
	}

	if alg != types.AlgorithmSpecRsaAesKeyWrapSha256 {
		out, sealErr := rsa.EncryptOAEP(sha256.New(), rand.Reader, k, material, nil)
		if sealErr != nil {
			return nil
		}

		return out
	}

	aesKey := make([]byte, aesKeyLen)
	_, _ = rand.Read(aesKey)

	sealed, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, k, aesKey, nil)
	if err != nil {
		return nil
	}

	return append(sealed, keyWrapPad(aesKey, material)...)
}

// aesKeyLen is the AES-256 key RSA_AES_KEY_WRAP_SHA_256 wraps material
// under, and the length of a symmetric key's material.
const aesKeyLen = 32

// keyWrapPad is RFC 5649 AES key wrap with padding of material under kek.
func keyWrapPad(kek, material []byte) []byte {
	const semi = 8

	block, err := aes.NewCipher(kek)
	if err != nil {
		panic(err) // kek is always aesKeyLen bytes
	}

	padded := make([]byte, (len(material)+semi-1)/semi*semi)
	copy(padded, material)

	var a [semi]byte
	copy(a[:4], []byte{0xa6, 0x59, 0x59, 0xa6})
	binary.BigEndian.PutUint32(a[4:], uint32(len(material))) //nolint:gosec // key material is far below 4 GiB

	var b [2 * semi]byte

	n := len(padded) / semi
	if n == 1 {
		copy(b[:semi], a[:])
		copy(b[semi:], padded)
		block.Encrypt(b[:], b[:])

		return b[:]
	}

	for j := range 6 {
		for i := range n {
			copy(b[:semi], a[:])
			copy(b[semi:], padded[i*semi:(i+1)*semi])
			block.Encrypt(b[:], b[:])
			copy(a[:], b[:semi])
			binary.BigEndian.PutUint64(a[:], binary.BigEndian.Uint64(a[:])^uint64(n*j+i+1))
			copy(padded[i*semi:], b[semi:])
		}
	}

	return append(a[:], padded...)
}

// privateDER is key as a DER PKCS #8 private key, the material an asymmetric
// key imports.
func privateDER(key crypto.Signer) []byte {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		panic(err) // the harness's own RSA and NIST curve keys always marshal
	}

	return der
}

// publicDER is key's public key as a DER SubjectPublicKeyInfo, as
// GetPublicKey answers it.
func publicDER(key crypto.Signer) []byte {
	der, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		panic(err) // the harness's own RSA and NIST curve keys always marshal
	}

	return der
}

// ecdhCurve is the crypto/ecdh curve of a NIST key spec.
func ecdhCurve(spec types.KeySpec) ecdh.Curve {
	switch spec {
	case types.KeySpecEccNistP384:
		return ecdh.P384()
	case types.KeySpecEccNistP521:
		return ecdh.P521()
	default:
		return ecdh.P256()
	}
}
