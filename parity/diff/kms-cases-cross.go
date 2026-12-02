package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
)

// tagCustomID is the tag both sides read as the id of the key CreateKey
// makes. A cross case gives its key one id on both sides, so a ciphertext
// one side made names the key on the other.
const tagCustomID = "_custom_id_"

// crossMessage is the plaintext and the message of the cross cases.
var crossMessage = []byte("made on one side, read on the other")

// rsaBits is the size of the RSA key the RSA cross case imports.
const rsaBits = 2048

// kmsCrossCases import the same key material on both sides, then each side
// reads what the other made: it decrypts the other's ciphertext and data
// key, and verifies the other's signatures and MAC (Case.Cross).
func kmsCrossCases() []*Case {
	rsaKey, err := rsa.GenerateKey(rand.Reader, rsaBits)
	if err != nil {
		panic(err) // crypto/rand does not fail
	}

	eccKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err) // crypto/rand does not fail
	}

	return []*Case{
		crossSymmetricCase(),
		crossSignCase("kms/cross/sign/RSA_2048", types.KeySpecRsa2048, rsaKey, types.AlgorithmSpecRsaAesKeyWrapSha256,
			rsaSigning),
		crossSignCase("kms/cross/sign/ECC_NIST_P256", types.KeySpecEccNistP256, eccKey,
			types.AlgorithmSpecRsaesOaepSha256, []types.SigningAlgorithmSpec{types.SigningAlgorithmSpecEcdsaSha256}),
		crossMACCase(),
	}
}

// freshBytes is n bytes from crypto/rand.
func freshBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)

	return b
}

// newKeyID is a random key id, in the form CreateKey makes.
func newKeyID() string {
	b := freshBytes(16)     //nolint:mnd // a UUID's 16 bytes
	b[6] = b[6]&0x0f | 0x40 //nolint:mnd // RFC 9562: version 4
	b[8] = b[8]&0x3f | 0x80 //nolint:mnd // RFC 9562: the variant bits

	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// importedKey creates a key of in's spec and usage with Origin EXTERNAL and
// the id id, and imports material into it, wrapped as alg names. Every call
// is setup, so a refusal on both sides stops the run.
func importedKey(
	ctx context.Context, s *Session, in *kms.CreateKeyInput, id string, alg types.AlgorithmSpec, material []byte,
) {
	req := *in
	req.Origin = types.OriginTypeExternal
	req.Tags = []types.Tag{kmsTag(tagCustomID, id)}
	createKey(ctx, s, &req)

	s.setup(func() string {
		pub, token := importParams(ctx, s, id, alg)

		out, _ := call(ctx, s, opImportMaterial, &kms.ImportKeyMaterialInput{
			KeyId: aws.String(id), ImportToken: token, EncryptedKeyMaterial: wrapMaterial(pub, alg, material),
			ExpirationModel: types.ExpirationModelTypeKeyMaterialDoesNotExpire,
		}, s.side.kms().ImportKeyMaterial)
		if out == nil {
			return ""
		}

		return string(token)
	})
}

// The names a cross case keeps its values under.
const (
	keptContext   = "ciphertext with a context"
	keptBare      = "ciphertext"
	keptDataKey   = "data key ciphertext"
	keptDataPlain = "data key plaintext"
	keptMAC       = "mac"
)

// crossSymmetricCase imports one AES key on both sides; each side decrypts
// the other's ciphertexts and data key.
func crossSymmetricCase() *Case {
	id, material := newKeyID(), freshBytes(aesKeyLen)
	ec := map[string]string{"made": "elsewhere"}

	return &Case{
		Name: "kms/cross/symmetric",
		Body: func(ctx context.Context, s *Session) {
			importedKey(ctx, s, &kms.CreateKeyInput{}, id, types.AlgorithmSpecRsaesOaepSha256, material)
			describeKey(ctx, s, id)
			s.keep(keptContext, encrypt(ctx, s, &kms.EncryptInput{
				KeyId: aws.String(id), Plaintext: crossMessage, EncryptionContext: ec,
			}))
			s.keep(keptBare, encrypt(ctx, s, &kms.EncryptInput{KeyId: aws.String(id), Plaintext: crossMessage}))

			out, _ := call(ctx, s, opGenDataKey,
				&kms.GenerateDataKeyInput{KeyId: aws.String(id), KeySpec: types.DataKeySpecAes256}, s.side.kms().GenerateDataKey)
			s.keep(keptDataKey, blobOf(out))
			s.keep(keptDataPlain, plaintextOf(out))
		},
		Cross: func(ctx context.Context, s, peer *Session) {
			decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: peer.keptBy(keptContext), EncryptionContext: ec})
			decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: peer.keptBy(keptContext)})
			decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: peer.keptBy(keptBare), KeyId: aws.String(id)})
			reEncrypt(ctx, s, peer.keptBy(keptBare), id, id)
			s.fact("the other side's data key decrypts to its plaintext",
				decryptsTo(ctx, s, peer.keptBy(keptDataKey), peer.keptBy(keptDataPlain), 0))
		},
	}
}

// crossSignCase imports key on both sides. Each side signs a message and its
// digest under each algorithm, checked against its GetPublicKey answer, and
// verifies a signature the harness made with key; then each verifies the
// other side's signatures.
func crossSignCase(
	name string, spec types.KeySpec, key crypto.Signer, wrap types.AlgorithmSpec, algs []types.SigningAlgorithmSpec,
) *Case {
	id, material := newKeyID(), privateDER(key)
	kinds := []types.MessageType{types.MessageTypeRaw, types.MessageTypeDigest}

	message := func(alg types.SigningAlgorithmSpec, kind types.MessageType) []byte {
		if kind == types.MessageTypeDigest {
			return digestOf(alg, types.MessageTypeRaw, matrixMessage)
		}

		return matrixMessage
	}

	return &Case{
		Name: name,
		Body: func(ctx context.Context, s *Session) {
			importedKey(ctx, s, specKey(spec, types.KeyUsageTypeSignVerify), id, wrap, material)
			pub := getPublicKey(ctx, s, id)
			s.fact("GetPublicKey answers the imported key's public key", sameBytes(pub, publicDER(key)))

			for _, alg := range algs {
				for _, kind := range kinds {
					s.keep(string(alg)+" "+string(kind), signChecked(ctx, s, id, pub, alg, kind))
					verify(ctx, s, &kms.VerifyInput{
						KeyId: aws.String(id), SigningAlgorithm: alg, MessageType: kind, Message: message(alg, kind),
						Signature: signLocally(key, alg, kind, message(alg, kind)),
					})
				}
			}
		},
		Cross: func(ctx context.Context, s, peer *Session) {
			for _, alg := range algs {
				for _, kind := range kinds {
					verify(ctx, s, &kms.VerifyInput{
						KeyId: aws.String(id), SigningAlgorithm: alg, MessageType: kind, Message: message(alg, kind),
						Signature: peer.keptBy(string(alg) + " " + string(kind)),
					})
				}
			}
		},
	}
}

// signLocally signs msg as kind under alg with key, as a client holding the
// key material signs: RSASSA-PSS with a salt as long as the hash, PKCS #1
// v1.5, or ECDSA in DER.
func signLocally(key crypto.Signer, alg types.SigningAlgorithmSpec, kind types.MessageType, msg []byte) []byte {
	h := signingHash(alg)

	var opts crypto.SignerOpts = h
	if strings.HasPrefix(string(alg), "RSASSA_PSS_") {
		opts = &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: h}
	}

	sig, err := key.Sign(rand.Reader, digestOf(alg, kind, msg), opts)
	if err != nil {
		panic(err) // the harness's own keys sign any digest of their hash
	}

	return sig
}

// crossMACCase imports one HMAC_256 key on both sides; each side's MAC is
// checked against the HMAC the harness computes, and verified on the other
// side.
func crossMACCase() *Case {
	id, material := newKeyID(), freshBytes(sha256.Size)
	alg := types.MacAlgorithmSpecHmacSha256

	return &Case{
		Name: "kms/cross/mac",
		Body: func(ctx context.Context, s *Session) {
			importedKey(ctx, s, specKey(types.KeySpecHmac256, types.KeyUsageTypeGenerateVerifyMac), id,
				types.AlgorithmSpecRsaesOaepSha256, material)

			mac := generateMac(ctx, s, id, alg, crossMessage)
			s.keep(keptMAC, mac)

			want := hmac.New(sha256.New, material)
			want.Write(crossMessage)
			s.fact("GenerateMac is the HMAC of the imported material", sameBytes(mac, want.Sum(nil)))
		},
		Cross: func(ctx context.Context, s, peer *Session) {
			verifyMac(ctx, s, id, alg, crossMessage, peer.keptBy(keptMAC))
		},
	}
}

// sameBytes is matches when got is want, differs otherwise, and "no answer" when
// the call that should have answered got answered nothing.
func sameBytes(got, want []byte) string {
	switch {
	case len(got) == 0:
		return "no answer"
	case bytes.Equal(got, want):
		return matches
	default:
		return differs
	}
}
