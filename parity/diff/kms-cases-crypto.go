package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/aws/smithy-go"
)

// grantee is the principal the grant cases name.
const grantee = "arn:aws:iam::" + account + ":role/grantee"

// noGrant is a grant id no grant has: 64 hex digits, the form of KMS's ids.
var noGrant = strings.Repeat("0", 64) //nolint:mnd // the length of a KMS grant id

func kmsGrantCases() []*Case {
	return []*Case{grantCase(), grantInvalidCase()}
}

// createGrant creates a grant on id and answers its id and token, or empty
// strings when the call answered none.
func createGrant(ctx context.Context, s *Session, in *kms.CreateGrantInput) (id, token string) {
	out, _ := call(ctx, s, opCreateGrant, in, s.side.kms().CreateGrant)
	if out == nil {
		return "", ""
	}

	return aws.ToString(out.GrantId), aws.ToString(out.GrantToken)
}

func listGrants(ctx context.Context, s *Session, in *kms.ListGrantsInput) {
	_, _ = call(ctx, s, opListGrants, in, s.side.kms().ListGrants)
}

// grantCase creates grants, lists them, uses one, and retires and revokes
// them.
func grantCase() *Case {
	return keyCase("kms/grant/crud", nil, func(ctx context.Context, s *Session, id string) {
		ops := []types.GrantOperation{types.GrantOperationEncrypt, types.GrantOperationDecrypt}
		first, token := createGrant(ctx, s, &kms.CreateGrantInput{
			KeyId: aws.String(id), GranteePrincipal: aws.String(grantee), Operations: ops,
			Name: aws.String("first"), RetiringPrincipal: aws.String(grantee),
			Constraints: &types.GrantConstraints{EncryptionContextSubset: map[string]string{"a": "1"}},
		})
		second, _ := createGrant(ctx, s, &kms.CreateGrantInput{
			KeyId: aws.String(keyARN(region, id)), GranteePrincipal: aws.String(grantee), Operations: ops,
		})

		listGrants(ctx, s, &kms.ListGrantsInput{KeyId: aws.String(id)})
		listGrants(ctx, s, &kms.ListGrantsInput{KeyId: aws.String(id), GrantId: aws.String(first)})
		listGrants(ctx, s, &kms.ListGrantsInput{KeyId: aws.String(id), GranteePrincipal: aws.String(grantee)})
		_, _ = call(ctx, s, "ListRetirableGrants", &kms.ListRetirableGrantsInput{RetiringPrincipal: aws.String(grantee)},
			s.side.kms().ListRetirableGrants)
		encrypt(ctx, s, &kms.EncryptInput{KeyId: aws.String(id), Plaintext: []byte("p"), GrantTokens: []string{token}})
		_, _ = call(ctx, s, "RetireGrant", &kms.RetireGrantInput{KeyId: aws.String(id), GrantId: aws.String(first)},
			s.side.kms().RetireGrant)
		revoke(ctx, s, id, second)
		revoke(ctx, s, id, second)
		listGrants(ctx, s, &kms.ListGrantsInput{KeyId: aws.String(id)})
		listGrants(ctx, s, &kms.ListGrantsInput{KeyId: aws.String(noKey)})
	})
}

func revoke(ctx context.Context, s *Session, key, grant string) {
	_, _ = call(ctx, s, "RevokeGrant", &kms.RevokeGrantInput{KeyId: aws.String(key), GrantId: aws.String(grant)},
		s.side.kms().RevokeGrant)
}

// grantInvalidCase sends CreateGrant, RetireGrant and RevokeGrant what they
// refuse.
func grantInvalidCase() *Case {
	return keyCase("kms/grant/invalid", nil, func(ctx context.Context, s *Session, id string) {
		for _, in := range []*kms.CreateGrantInput{
			{KeyId: aws.String(id), Operations: []types.GrantOperation{types.GrantOperationEncrypt}},
			{KeyId: aws.String(id), GranteePrincipal: aws.String(grantee)},
			{KeyId: aws.String(id), GranteePrincipal: aws.String(grantee), Operations: []types.GrantOperation{"Nope"}},
			{
				KeyId: aws.String(id), GranteePrincipal: aws.String(grantee),
				Operations: []types.GrantOperation{types.GrantOperationSign},
			},
			{
				KeyId: aws.String(noKey), GranteePrincipal: aws.String(grantee),
				Operations: []types.GrantOperation{types.GrantOperationEncrypt},
			},
		} {
			_, _ = createGrant(ctx, s, in)
		}

		revoke(ctx, s, id, noGrant)
		_, _ = call(ctx, s, "RetireGrant", &kms.RetireGrantInput{GrantToken: aws.String("not-a-token")},
			s.side.kms().RetireGrant)
		_, _ = call(ctx, s, "RetireGrant", &kms.RetireGrantInput{}, s.side.kms().RetireGrant)
	})
}

func kmsPolicyCases() []*Case {
	return []*Case{
		keyCase("kms/policy/crud", nil, func(ctx context.Context, s *Session, id string) {
			get := func(name *string) {
				_, _ = call(ctx, s, "GetKeyPolicy", &kms.GetKeyPolicyInput{KeyId: aws.String(id), PolicyName: name},
					s.side.kms().GetKeyPolicy)
			}
			put := func(name, policy *string) {
				_, _ = call(ctx, s, "PutKeyPolicy",
					&kms.PutKeyPolicyInput{KeyId: aws.String(id), PolicyName: name, Policy: policy},
					s.side.kms().PutKeyPolicy)
			}

			get(aws.String("default"))
			get(nil)
			get(aws.String("other"))
			_, _ = call(ctx, s, "ListKeyPolicies", &kms.ListKeyPoliciesInput{KeyId: aws.String(id)},
				s.side.kms().ListKeyPolicies)
			put(aws.String("default"), aws.String(keyPolicy("kms:Encrypt")))
			get(aws.String("default"))
			put(nil, aws.String(keyPolicy("kms:Decrypt")))
			get(nil)
			put(aws.String("other"), aws.String(keyPolicy("kms:*")))
			put(aws.String("default"), aws.String("not json"))
			put(aws.String("default"), nil)
			_, _ = call(ctx, s, "ListKeyPolicies", &kms.ListKeyPoliciesInput{KeyId: aws.String(noKey)},
				s.side.kms().ListKeyPolicies)
		}),
		rotationCase(),
	}
}

// rotationCase turns rotation on and off, on a symmetric key and on keys
// that cannot rotate.
func rotationCase() *Case {
	return keyCase("kms/key/rotation", nil, func(ctx context.Context, s *Session, id string) {
		status := func(ref string) {
			_, _ = call(ctx, s, "GetKeyRotationStatus", &kms.GetKeyRotationStatusInput{KeyId: aws.String(ref)},
				s.side.kms().GetKeyRotationStatus)
		}
		enable := func(ref string, days *int32) {
			_, _ = call(ctx, s, "EnableKeyRotation",
				&kms.EnableKeyRotationInput{KeyId: aws.String(ref), RotationPeriodInDays: days},
				s.side.kms().EnableKeyRotation)
		}

		status(id)
		enable(id, nil)
		status(id)
		enable(id, aws.Int32(rotationDays))
		status(id)
		enable(id, aws.Int32(rotationDaysBad))
		_, _ = call(ctx, s, "DisableKeyRotation", &kms.DisableKeyRotationInput{KeyId: aws.String(id)},
			s.side.kms().DisableKeyRotation)
		status(id)

		signing := createKey(ctx, s, second(specKey(types.KeySpecRsa2048, types.KeyUsageTypeSignVerify)))
		enable(signing, nil)
		status(signing)
		status(noKey)
	})
}

func kmsCryptoCases() []*Case {
	return []*Case{contextCase(), encryptCase(), dataKeyCase(), reEncryptCase(), signCase(), macCase()}
}

// contextCase decrypts under encryption contexts that match the one the
// ciphertext was made with, and under ones that do not.
func contextCase() *Case {
	return keyCase("kms/crypto/context", nil, func(ctx context.Context, s *Session, id string) {
		ec := map[string]string{"b": "2", "a": "1"}
		blob := encrypt(ctx, s, &kms.EncryptInput{KeyId: aws.String(id), Plaintext: []byte("p"), EncryptionContext: ec})
		empty := encrypt(ctx, s, &kms.EncryptInput{
			KeyId: aws.String(id), Plaintext: []byte("p"), EncryptionContext: map[string]string{},
		})

		for _, try := range []map[string]string{
			{"a": "1", "b": "2"}, nil, {"a": "1"}, {"a": "1", "b": "2", "c": "3"}, {"a": "1", "b": "x"},
		} {
			decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: blob, EncryptionContext: try})
		}

		decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: empty})
		decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: empty, EncryptionContext: map[string]string{"a": "1"}})
	})
}

// encryptCase encrypts and decrypts a fixed plaintext, at its size limits,
// and sends what Encrypt and Decrypt refuse.
func encryptCase() *Case {
	return keyCase("kms/crypto/encrypt", nil, func(ctx context.Context, s *Session, id string) {
		blob := encrypt(ctx, s, plain(id))
		other := createKey(ctx, s, second(&kms.CreateKeyInput{}))

		decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: blob})
		decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: blob, KeyId: aws.String(id)})
		decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: blob, KeyId: aws.String(other)})
		decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: []byte("not a ciphertext")})
		decrypt(ctx, s, &kms.DecryptInput{})

		big := encrypt(ctx, s, &kms.EncryptInput{KeyId: aws.String(id), Plaintext: make([]byte, plaintextMax)})
		decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: big})
		encrypt(ctx, s, &kms.EncryptInput{KeyId: aws.String(id), Plaintext: make([]byte, plaintextMax+1)})
		encrypt(ctx, s, &kms.EncryptInput{KeyId: aws.String(id), Plaintext: []byte{}})
		encrypt(ctx, s, &kms.EncryptInput{KeyId: aws.String(id)})
		encrypt(ctx, s, &kms.EncryptInput{
			KeyId: aws.String(id), Plaintext: []byte("p"), EncryptionAlgorithm: types.EncryptionAlgorithmSpecRsaesOaepSha256,
		})
		encrypt(ctx, s, &kms.EncryptInput{KeyId: aws.String(noKey), Plaintext: []byte("p")})
	})
}

// dataKeyCase generates data keys of each size form, compared by length, and
// reads each one back on the side that made it, since its plaintext is
// random: every data key, the one GenerateDataKeyWithoutPlaintext makes and
// the ReEncrypt of the first decrypt, and each fact records what they gave.
func dataKeyCase() *Case {
	return keyCase("kms/crypto/data-key", nil, func(ctx context.Context, s *Session, id string) {
		gen := func(in *kms.GenerateDataKeyInput) *kms.GenerateDataKeyOutput {
			out, _ := call(ctx, s, opGenDataKey, in, s.side.kms().GenerateDataKey)

			return out
		}

		aes256 := gen(&kms.GenerateDataKeyInput{KeyId: aws.String(id), KeySpec: types.DataKeySpecAes256})
		aes128 := gen(&kms.GenerateDataKeyInput{KeyId: aws.String(id), KeySpec: types.DataKeySpecAes128})
		bytes32 := gen(&kms.GenerateDataKeyInput{KeyId: aws.String(id), NumberOfBytes: aws.Int32(sha256.Size)})
		gen(&kms.GenerateDataKeyInput{KeyId: aws.String(id)})
		gen(&kms.GenerateDataKeyInput{
			KeyId: aws.String(id), KeySpec: types.DataKeySpecAes256, NumberOfBytes: aws.Int32(sha256.Size),
		})
		gen(&kms.GenerateDataKeyInput{KeyId: aws.String(id), NumberOfBytes: aws.Int32(0)})
		gen(&kms.GenerateDataKeyInput{KeyId: aws.String(id), NumberOfBytes: aws.Int32(plaintextMax/4 + 1)})

		var sealed []byte

		without, _ := call(ctx, s, "GenerateDataKeyWithoutPlaintext",
			&kms.GenerateDataKeyWithoutPlaintextInput{KeyId: aws.String(id), KeySpec: types.DataKeySpecAes256},
			s.side.kms().GenerateDataKeyWithoutPlaintext)
		if without != nil {
			sealed = without.CiphertextBlob
		}

		moved := reEncrypt(ctx, s, blobOf(aes256), id, id)
		_, _ = call(ctx, s, opGenRandom, &kms.GenerateRandomInput{NumberOfBytes: aws.Int32(sha256.Size)},
			s.side.kms().GenerateRandom)
		_, _ = call(ctx, s, opGenRandom, &kms.GenerateRandomInput{NumberOfBytes: aws.Int32(0)},
			s.side.kms().GenerateRandom)
		bytes64 := gen(&kms.GenerateDataKeyInput{KeyId: aws.String(id), NumberOfBytes: aws.Int32(dataKeyBytes)})
		_, _ = call(ctx, s, opGenRandom, &kms.GenerateRandomInput{NumberOfBytes: aws.Int32(randomBytes)},
			s.side.kms().GenerateRandom)

		for _, f := range []struct {
			name string
			key  *kms.GenerateDataKeyOutput
		}{
			{"GenerateDataKey AES_256's ciphertext decrypts to its plaintext", aes256},
			{"GenerateDataKey AES_128's ciphertext decrypts to its plaintext", aes128},
			{"GenerateDataKey NumberOfBytes=32's ciphertext decrypts to its plaintext", bytes32},
			{"GenerateDataKey NumberOfBytes=64's ciphertext decrypts to its plaintext", bytes64},
		} {
			s.fact(f.name, decryptsTo(ctx, s, blobOf(f.key), plaintextOf(f.key), 0))
		}

		s.fact("GenerateDataKeyWithoutPlaintext AES_256's ciphertext decrypts to 32 bytes",
			decryptsTo(ctx, s, sealed, nil, sha256.Size))
		s.fact("ReEncrypt of GenerateDataKey AES_256's ciphertext decrypts to that data key's plaintext",
			decryptsTo(ctx, s, moved, plaintextOf(aes256), 0))
	})
}

// The sizes other than 32 bytes the data key case asks for.
const (
	dataKeyBytes = 64
	randomBytes  = 16
)

func blobOf(key *kms.GenerateDataKeyOutput) []byte {
	if key == nil {
		return nil
	}

	return key.CiphertextBlob
}

func plaintextOf(key *kms.GenerateDataKeyOutput) []byte {
	if key == nil {
		return nil
	}

	return key.Plaintext
}

// decryptsTo decrypts blob on the side that made it, unrecorded, since what it
// holds is random, and answers whether it holds want, or, when want is nil,
// size bytes: "matches", "differs", the error's code, or "no ciphertext" when
// the call that should have made blob answered none. The answer is relative
// to the side's own data key, so LocalStack's 32-byte AES_128 key matches
// too; its length is compared in the GenerateDataKey answer.
func decryptsTo(ctx context.Context, s *Session, blob, want []byte, size int) string {
	if blob == nil {
		return "no ciphertext"
	}

	out, err := s.side.kms().Decrypt(ctx, &kms.DecryptInput{CiphertextBlob: blob})
	if apiErr, ok := errors.AsType[smithy.APIError](err); ok {
		return apiErr.ErrorCode()
	}

	if err != nil {
		if s.fatal == nil {
			s.fatal = fmt.Errorf("%w: side %s, %s: %w", errNoAnswer, s.side.label, opDecrypt, err)
		}

		return "no answer"
	}

	switch {
	case want != nil && bytes.Equal(out.Plaintext, want), want == nil && len(out.Plaintext) == size:
		return "matches"
	default:
		return "differs"
	}
}

// reEncrypt moves blob from source to dest. It names SourceKeyId, which
// LocalStack needs for a symmetric blob (it answers 500 without one).
func reEncrypt(ctx context.Context, s *Session, blob []byte, source, dest string) []byte {
	out, _ := call(ctx, s, opReEncrypt, &kms.ReEncryptInput{
		CiphertextBlob: blob, SourceKeyId: aws.String(source), DestinationKeyId: aws.String(dest),
	}, s.side.kms().ReEncrypt)
	if out == nil {
		return nil
	}

	return out.CiphertextBlob
}

// reEncryptCase moves a ciphertext to another key and decrypts it there.
func reEncryptCase() *Case {
	return keyCase("kms/crypto/re-encrypt", nil, func(ctx context.Context, s *Session, id string) {
		dest := createKey(ctx, s, second(&kms.CreateKeyInput{}))
		blob := encrypt(ctx, s, plain(id))

		moved := reEncrypt(ctx, s, blob, id, dest)
		decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: moved})
		decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: moved, KeyId: aws.String(id)})
		reEncrypt(ctx, s, blob, id, noKey)
		reEncrypt(ctx, s, blob, dest, dest)
		_, _ = call(ctx, s, opReEncrypt, &kms.ReEncryptInput{
			CiphertextBlob: blob, SourceKeyId: aws.String(id), DestinationKeyId: aws.String(dest),
			DestinationEncryptionContext: map[string]string{"a": "1"},
		}, s.side.kms().ReEncrypt)
		_, _ = call(ctx, s, opReEncrypt, &kms.ReEncryptInput{
			CiphertextBlob: blob, DestinationKeyId: aws.String(dest),
		}, s.side.kms().ReEncrypt)
	})
}

// signCase signs and verifies on an RSA and an ECC key, a message and a
// digest, and verifies what does not match.
func signCase() *Case {
	return &Case{
		Name: "kms/crypto/sign",
		Body: func(ctx context.Context, s *Session) {
			rsa := createKey(ctx, s, specKey(types.KeySpecRsa2048, types.KeyUsageTypeSignVerify))
			ecc := createKey(ctx, s, second(specKey(types.KeySpecEccNistP256, types.KeyUsageTypeSignVerify)))
			digest := sha256.Sum256([]byte("m"))
			// pss is the RSASSA_PSS signature of "m", which the negative
			// Verify calls at the end reuse.
			var pss []byte

			for _, tc := range []struct {
				key  string
				alg  types.SigningAlgorithmSpec
				kind types.MessageType
				msg  []byte
			}{
				{rsa, types.SigningAlgorithmSpecRsassaPssSha256, types.MessageTypeRaw, []byte("m")},
				{rsa, types.SigningAlgorithmSpecRsassaPkcs1V15Sha256, types.MessageTypeDigest, digest[:]},
				{ecc, types.SigningAlgorithmSpecEcdsaSha256, types.MessageTypeRaw, []byte("m")},
			} {
				sig := sign(ctx, s, &kms.SignInput{
					KeyId: aws.String(tc.key), SigningAlgorithm: tc.alg, MessageType: tc.kind, Message: tc.msg,
				})
				if tc.alg == types.SigningAlgorithmSpecRsassaPssSha256 {
					pss = sig
				}

				verify(ctx, s, &kms.VerifyInput{
					KeyId: aws.String(tc.key), SigningAlgorithm: tc.alg, MessageType: tc.kind, Message: tc.msg, Signature: sig,
				})
				verify(ctx, s, &kms.VerifyInput{
					KeyId: aws.String(tc.key), SigningAlgorithm: tc.alg, Message: []byte("other"), Signature: sig,
				})
			}

			sign(ctx, s, &kms.SignInput{
				KeyId: aws.String(ecc), SigningAlgorithm: types.SigningAlgorithmSpecRsassaPssSha256, Message: []byte("m"),
			})
			sign(ctx, s, &kms.SignInput{
				KeyId: aws.String(rsa), SigningAlgorithm: types.SigningAlgorithmSpecRsassaPssSha256,
				MessageType: types.MessageTypeDigest, Message: []byte("short"),
			})

			for _, in := range []*kms.VerifyInput{
				// A corrupted signature.
				{
					KeyId: aws.String(rsa), SigningAlgorithm: types.SigningAlgorithmSpecRsassaPssSha256, Message: []byte("m"),
					Signature: corrupt(pss),
				},
				// The other key's signature.
				{
					KeyId: aws.String(ecc), SigningAlgorithm: types.SigningAlgorithmSpecEcdsaSha256, Message: []byte("m"),
					Signature: pss,
				},
				// A signature checked under another algorithm than the one that made it.
				{
					KeyId: aws.String(rsa), SigningAlgorithm: types.SigningAlgorithmSpecRsassaPkcs1V15Sha256,
					Message: []byte("m"), Signature: pss,
				},
			} {
				verify(ctx, s, in)
			}
		},
	}
}

// corrupt is sig with its last byte flipped, or a one-byte signature when
// Sign answered none.
func corrupt(sig []byte) []byte {
	if len(sig) == 0 {
		return []byte{1}
	}

	out := bytes.Clone(sig)
	out[len(out)-1] ^= 0xff

	return out
}

func sign(ctx context.Context, s *Session, in *kms.SignInput) []byte {
	out, _ := call(ctx, s, opSign, in, s.side.kms().Sign)
	if out == nil {
		return nil
	}

	return out.Signature
}

func verify(ctx context.Context, s *Session, in *kms.VerifyInput) {
	_, _ = call(ctx, s, opVerify, in, s.side.kms().Verify)
}

// macCase generates a MAC and verifies it, a changed message and another
// algorithm.
func macCase() *Case {
	return keyCase("kms/crypto/mac", specKey(types.KeySpecHmac256, types.KeyUsageTypeGenerateVerifyMac),
		func(ctx context.Context, s *Session, id string) {
			alg := types.MacAlgorithmSpecHmacSha256
			out, _ := call(ctx, s, opGenerateMac,
				&kms.GenerateMacInput{KeyId: aws.String(id), MacAlgorithm: alg, Message: []byte("m")},
				s.side.kms().GenerateMac)

			var mac []byte
			if out != nil {
				mac = out.Mac
			}

			for _, in := range []*kms.VerifyMacInput{
				{KeyId: aws.String(id), MacAlgorithm: alg, Message: []byte("m"), Mac: mac},
				{KeyId: aws.String(id), MacAlgorithm: alg, Message: []byte("other"), Mac: mac},
				{KeyId: aws.String(id), MacAlgorithm: types.MacAlgorithmSpecHmacSha512, Message: []byte("m"), Mac: mac},
			} {
				_, _ = call(ctx, s, opVerifyMac, in, s.side.kms().VerifyMac)
			}

			_, _ = call(ctx, s, opGenerateMac,
				&kms.GenerateMacInput{KeyId: aws.String(id), MacAlgorithm: types.MacAlgorithmSpecHmacSha384, Message: []byte("m")},
				s.side.kms().GenerateMac)
		})
}
