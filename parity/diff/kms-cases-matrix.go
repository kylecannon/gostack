package main

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
)

// Operations the matrix and cross cases name more than once.
const (
	opGetPublicKey   = "GetPublicKey"
	opDeriveSecret   = "DeriveSharedSecret"
	opImportParams   = "GetParametersForImport"
	opImportMaterial = "ImportKeyMaterial"
)

// matrixMessage is the message every matrix Sign signs.
var matrixMessage = []byte("the key-spec matrix message")

// The RSA signing and encryption algorithms, which every RSA key spec lists.
var (
	rsaSigning = []types.SigningAlgorithmSpec{
		types.SigningAlgorithmSpecRsassaPssSha256, types.SigningAlgorithmSpecRsassaPssSha384,
		types.SigningAlgorithmSpecRsassaPssSha512, types.SigningAlgorithmSpecRsassaPkcs1V15Sha256,
		types.SigningAlgorithmSpecRsassaPkcs1V15Sha384, types.SigningAlgorithmSpecRsassaPkcs1V15Sha512,
	}
	rsaEncryption = []types.EncryptionAlgorithmSpec{
		types.EncryptionAlgorithmSpecRsaesOaepSha1, types.EncryptionAlgorithmSpecRsaesOaepSha256,
	}
)

// rsaSpecs are the RSA key specs, with the largest plaintext each OAEP hash
// takes under them: the modulus in bytes less twice the hash and two.
var rsaSpecs = []struct {
	spec       types.KeySpec
	sha1, s256 int
}{
	{types.KeySpecRsa2048, 214, 190},
	{types.KeySpecRsa3072, 342, 318},
	{types.KeySpecRsa4096, 470, 446},
}

// eccSigning is each elliptic-curve signing spec and the algorithm AWS lists
// for it.
var eccSigning = []struct {
	spec types.KeySpec
	alg  types.SigningAlgorithmSpec
}{
	{types.KeySpecEccNistP256, types.SigningAlgorithmSpecEcdsaSha256},
	{types.KeySpecEccNistP384, types.SigningAlgorithmSpecEcdsaSha384},
	{types.KeySpecEccNistP521, types.SigningAlgorithmSpecEcdsaSha512},
	{types.KeySpecEccSecgP256k1, types.SigningAlgorithmSpecEcdsaSha256},
}

// hmacSpecs is each HMAC spec and its one MAC algorithm.
var hmacSpecs = []struct {
	spec types.KeySpec
	alg  types.MacAlgorithmSpec
}{
	{types.KeySpecHmac224, types.MacAlgorithmSpecHmacSha224},
	{types.KeySpecHmac256, types.MacAlgorithmSpecHmacSha256},
	{types.KeySpecHmac384, types.MacAlgorithmSpecHmacSha384},
	{types.KeySpecHmac512, types.MacAlgorithmSpecHmacSha512},
}

// agreementSpecs are the NIST curves a KEY_AGREEMENT key takes that the
// standard library's ECDH covers.
var agreementSpecs = []types.KeySpec{types.KeySpecEccNistP256, types.KeySpecEccNistP384, types.KeySpecEccNistP521}

// kmsMatrixCases is one case per key spec and usage: the key, its metadata
// and public key, and every algorithm it lists, with each Sign checked
// against the side's own public key as a fact.
func kmsMatrixCases() []*Case {
	cases := make([]*Case, 0, 2+2*len(rsaSpecs)+len(eccSigning)+len(hmacSpecs)+len(agreementSpecs))
	cases = append(cases, matrixSymmetricCase(), matrixUnsupportedCase())

	for _, r := range rsaSpecs {
		cases = append(cases,
			matrixSignCase(r.spec, rsaSigning...),
			matrixRSAEncryptCase(r.spec, r.sha1, r.s256))
	}

	for _, e := range eccSigning {
		cases = append(cases, matrixSignCase(e.spec, e.alg))
	}

	for _, h := range hmacSpecs {
		cases = append(cases, matrixMACCase(h.spec, h.alg))
	}

	for _, spec := range agreementSpecs {
		cases = append(cases, matrixAgreementCase(spec))
	}

	return cases
}

func matrixName(spec types.KeySpec, usage types.KeyUsageType) string {
	return "kms/matrix/" + string(spec) + "/" + string(usage)
}

// getPublicKey calls GetPublicKey and answers the public key, nil when the
// call answered none.
func getPublicKey(ctx context.Context, s *Session, id string) []byte {
	out, _ := call(ctx, s, opGetPublicKey, &kms.GetPublicKeyInput{KeyId: aws.String(id)}, s.side.kms().GetPublicKey)
	if out == nil {
		return nil
	}

	return out.PublicKey
}

// matrixSymmetricCase encrypts under each algorithm with a symmetric key.
func matrixSymmetricCase() *Case {
	spec, usage := types.KeySpecSymmetricDefault, types.KeyUsageTypeEncryptDecrypt

	return keyCase(matrixName(spec, usage), specKey(spec, usage), func(ctx context.Context, s *Session, id string) {
		describeKey(ctx, s, id)
		getPublicKey(ctx, s, id)

		for _, alg := range append([]types.EncryptionAlgorithmSpec{types.EncryptionAlgorithmSpecSymmetricDefault},
			rsaEncryption...) {
			blob := encrypt(ctx, s, &kms.EncryptInput{KeyId: aws.String(id), Plaintext: matrixMessage, EncryptionAlgorithm: alg})
			decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: blob, KeyId: aws.String(id), EncryptionAlgorithm: alg})
		}

		sign(ctx, s, &kms.SignInput{
			KeyId: aws.String(id), SigningAlgorithm: types.SigningAlgorithmSpecRsassaPssSha256, Message: matrixMessage,
		})
	})
}

// matrixUnsupportedCase creates a key of each spec of the model that
// neither side builds.
func matrixUnsupportedCase() *Case {
	return &Case{
		Name: "kms/matrix/unsupported",
		Body: func(ctx context.Context, s *Session) {
			for _, spec := range []types.KeySpec{
				types.KeySpecSm2, types.KeySpecMlDsa44, types.KeySpecMlDsa65, types.KeySpecMlDsa87,
				types.KeySpecEccNistEdwards25519,
			} {
				_, _ = call(ctx, s, opCreateKey, specKey(spec, types.KeyUsageTypeSignVerify), s.side.kms().CreateKey)
			}
		},
	}
}

// matrixSignCase signs a message and its digest under each algorithm, checks
// each signature with Verify on the side that made it, and records, as a
// fact, whether the signature verifies against the side's GetPublicKey
// answer by the scheme the algorithm names.
func matrixSignCase(spec types.KeySpec, algs ...types.SigningAlgorithmSpec) *Case {
	usage := types.KeyUsageTypeSignVerify

	return keyCase(matrixName(spec, usage), specKey(spec, usage), func(ctx context.Context, s *Session, id string) {
		describeKey(ctx, s, id)
		pub := getPublicKey(ctx, s, id)

		for _, alg := range algs {
			for _, kind := range []types.MessageType{types.MessageTypeRaw, types.MessageTypeDigest} {
				signChecked(ctx, s, id, pub, alg, kind)
			}
		}

		generateMac(ctx, s, id, types.MacAlgorithmSpecHmacSha256, matrixMessage)
		encrypt(ctx, s, &kms.EncryptInput{KeyId: aws.String(id), Plaintext: matrixMessage})
	})
}

// signChecked signs matrixMessage, or its digest, under alg, verifies the
// signature on the side, and records whether it verifies against pub as a
// fact. It answers the signature.
func signChecked(
	ctx context.Context, s *Session, id string, pub []byte, alg types.SigningAlgorithmSpec, kind types.MessageType,
) []byte {
	msg := matrixMessage
	if kind == types.MessageTypeDigest {
		msg = digestOf(alg, types.MessageTypeRaw, matrixMessage)
	}

	sig := sign(ctx, s, &kms.SignInput{KeyId: aws.String(id), SigningAlgorithm: alg, MessageType: kind, Message: msg})
	verify(ctx, s, &kms.VerifyInput{
		KeyId: aws.String(id), SigningAlgorithm: alg, MessageType: kind, Message: msg, Signature: sig,
	})
	s.fact("Sign "+string(alg)+" "+string(kind)+" verifies against GetPublicKey",
		verifyLocally(pub, alg, kind, msg, sig))

	return sig
}

// matrixRSAEncryptCase encrypts and decrypts under each RSA algorithm, at
// the largest plaintext each takes and one byte past it, and decrypts what a
// client sealed offline under the side's public key.
func matrixRSAEncryptCase(spec types.KeySpec, sha1Max, sha256Max int) *Case {
	usage := types.KeyUsageTypeEncryptDecrypt

	return keyCase(matrixName(spec, usage), specKey(spec, usage), func(ctx context.Context, s *Session, id string) {
		describeKey(ctx, s, id)
		pub := getPublicKey(ctx, s, id)

		for _, alg := range rsaEncryption {
			largest := sha256Max
			if alg == types.EncryptionAlgorithmSpecRsaesOaepSha1 {
				largest = sha1Max
			}

			blob := encrypt(ctx, s, &kms.EncryptInput{KeyId: aws.String(id), Plaintext: matrixMessage, EncryptionAlgorithm: alg})
			decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: blob, KeyId: aws.String(id), EncryptionAlgorithm: alg})
			encrypt(ctx, s, &kms.EncryptInput{
				KeyId: aws.String(id), Plaintext: make([]byte, largest), EncryptionAlgorithm: alg,
			})
			encrypt(ctx, s, &kms.EncryptInput{
				KeyId: aws.String(id), Plaintext: make([]byte, largest+1), EncryptionAlgorithm: alg,
			})
			decrypt(ctx, s, &kms.DecryptInput{
				CiphertextBlob: oaepEncrypt(pub, alg, matrixMessage), KeyId: aws.String(id), EncryptionAlgorithm: alg,
			})
		}

		encrypt(ctx, s, &kms.EncryptInput{
			KeyId: aws.String(id), Plaintext: matrixMessage, EncryptionAlgorithm: types.EncryptionAlgorithmSpecSymmetricDefault,
		})
	})
}

// matrixMACCase makes and checks a MAC under the spec's algorithm, and asks
// for the other algorithms.
func matrixMACCase(spec types.KeySpec, alg types.MacAlgorithmSpec) *Case {
	usage := types.KeyUsageTypeGenerateVerifyMac

	return keyCase(matrixName(spec, usage), specKey(spec, usage), func(ctx context.Context, s *Session, id string) {
		describeKey(ctx, s, id)
		getPublicKey(ctx, s, id)

		for _, h := range hmacSpecs {
			mac := generateMac(ctx, s, id, h.alg, matrixMessage)
			if h.alg == alg {
				verifyMac(ctx, s, id, alg, matrixMessage, mac)
			}
		}
	})
}

func generateMac(ctx context.Context, s *Session, id string, alg types.MacAlgorithmSpec, msg []byte) []byte {
	out, _ := call(ctx, s, opGenerateMac, &kms.GenerateMacInput{KeyId: aws.String(id), MacAlgorithm: alg, Message: msg},
		s.side.kms().GenerateMac)
	if out == nil {
		return nil
	}

	return out.Mac
}

func verifyMac(ctx context.Context, s *Session, id string, alg types.MacAlgorithmSpec, msg, mac []byte) {
	_, _ = call(ctx, s, opVerifyMac, &kms.VerifyMacInput{KeyId: aws.String(id), MacAlgorithm: alg, Message: msg, Mac: mac},
		s.side.kms().VerifyMac)
}

// matrixAgreementCase derives a shared secret with a key the harness holds,
// and records whether it is the secret the harness derives from the side's
// public key, as a fact.
func matrixAgreementCase(spec types.KeySpec) *Case {
	usage := types.KeyUsageTypeKeyAgreement

	peer, err := ecdhCurve(spec).GenerateKey(rand.Reader)
	if err != nil {
		panic(err) // crypto/rand does not fail
	}

	peerDER, err := x509.MarshalPKIXPublicKey(peer.PublicKey())
	if err != nil {
		panic(err) // a NIST curve key always marshals
	}

	return keyCase(matrixName(spec, usage), specKey(spec, usage), func(ctx context.Context, s *Session, id string) {
		describeKey(ctx, s, id)
		pub := getPublicKey(ctx, s, id)
		secret := deriveSecret(ctx, s, id, peerDER)
		s.fact("DeriveSharedSecret is the ECDH secret of the peer and GetPublicKey", agreesLocally(peer, pub, secret))
		sign(ctx, s, &kms.SignInput{
			KeyId: aws.String(id), SigningAlgorithm: types.SigningAlgorithmSpecEcdsaSha256, Message: matrixMessage,
		})
		deriveSecret(ctx, s, id, []byte("not a public key"))
	})
}

func deriveSecret(ctx context.Context, s *Session, id string, peer []byte) []byte {
	out, _ := call(ctx, s, opDeriveSecret, &kms.DeriveSharedSecretInput{
		KeyId: aws.String(id), KeyAgreementAlgorithm: types.KeyAgreementAlgorithmSpecEcdh, PublicKey: peer,
	}, s.side.kms().DeriveSharedSecret)
	if out == nil {
		return nil
	}

	return out.SharedSecret
}

// importParams calls GetParametersForImport for a wrapping key of
// RSA_2048 and answers the wrapping public key and the import token, and
// records, as a fact, how long after the call the parameters stay valid.
func importParams(ctx context.Context, s *Session, id string, alg types.AlgorithmSpec) (pub, token []byte) {
	at := time.Now()
	out, _ := call(ctx, s, opImportParams, &kms.GetParametersForImportInput{
		KeyId: aws.String(id), WrappingAlgorithm: alg, WrappingKeySpec: types.WrappingKeySpecRsa2048,
	}, s.side.kms().GetParametersForImport)

	if out == nil {
		s.fact("GetParametersForImport is valid for", "no answer")

		return nil, nil
	}

	valid := "no ParametersValidTo"
	if out.ParametersValidTo != nil {
		valid = strings.TrimSuffix(out.ParametersValidTo.Sub(at).Round(time.Hour).String(), "0m0s")
	}

	s.fact("GetParametersForImport is valid for", valid)

	return out.PublicKey, out.ImportToken
}
