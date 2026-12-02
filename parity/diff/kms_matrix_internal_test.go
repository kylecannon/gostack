package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_runPair checks that a Cross step runs on each side after both bodies,
// reads what the other side kept, and comes before teardown.
func Test_runPair(t *testing.T) {
	c := &Case{
		Name: "cross",
		Body: func(_ context.Context, s *Session) { s.keep("label", []byte(s.side.label)) },
		Cross: func(_ context.Context, s, peer *Session) {
			s.fact("the other side's label", string(peer.keptBy("label")))
		},
		Teardown: func(_ context.Context, s *Session) { s.fact("teardown", s.side.label) },
	}

	for range 20 {
		sa, sb := newSession(&side{label: "a"}, serviceKMS), newSession(&side{label: "b"}, serviceKMS)
		a, b := runPair(t.Context(), c, sa, sb)

		require.Len(t, a, 2)
		require.Len(t, b, 2)
		assert.Equal(t, "b", a[0].Answer.Output)
		assert.Equal(t, "a", b[0].Answer.Output)
		assert.Equal(t, phaseBody, a[0].Phase)
		assert.Equal(t, phaseTeardown, a[1].Phase)
		assert.Equal(t, "a", a[1].Answer.Output)
	}

	noBody := &Case{
		Name:  "cross without a body",
		Cross: func(_ context.Context, s, _ *Session) { s.fact("crossed", true) },
	}
	a, b := runPair(t.Context(), noBody, newSession(&side{label: "a"}, serviceKMS),
		newSession(&side{label: "b"}, serviceKMS))

	require.Len(t, a, 1)
	require.Len(t, b, 1)
	assert.Equal(t, phaseBody, a[0].Phase, "a Cross call is a body call when the case has no body")
	assert.Equal(t, phaseBody, b[0].Phase)
}

// Test_verifyLocally checks that a signature verifies only by the scheme its
// algorithm names: PSS is not PKCS #1 v1.5, and a raw r||s ECDSA signature is
// not DER.
func Test_verifyLocally(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, rsaBits)
	require.NoError(t, err)

	eccKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	raw, digest := types.MessageTypeRaw, types.MessageTypeDigest
	pss, pkcs := types.SigningAlgorithmSpecRsassaPssSha384, types.SigningAlgorithmSpecRsassaPkcs1V15Sha384
	ecdsa256 := types.SigningAlgorithmSpecEcdsaSha256
	msg := []byte("m")
	eccSig := signLocally(eccKey, ecdsa256, raw, msg)

	tests := []struct {
		name     string
		givePub  []byte
		giveAlg  types.SigningAlgorithmSpec
		giveKind types.MessageType
		giveMsg  []byte
		giveSig  []byte
		want     string
	}{
		{"PSS as PSS", publicDER(rsaKey), pss, raw, msg, signLocally(rsaKey, pss, raw, msg), verifies},
		{"PKCS1 as PKCS1", publicDER(rsaKey), pkcs, raw, msg, signLocally(rsaKey, pkcs, raw, msg), verifies},
		{"PKCS1 as PSS", publicDER(rsaKey), pss, raw, msg, signLocally(rsaKey, pkcs, raw, msg), notVerified},
		{"PSS as PKCS1", publicDER(rsaKey), pkcs, raw, msg, signLocally(rsaKey, pss, raw, msg), notVerified},
		{"PSS with no salt", publicDER(rsaKey), pss, raw, msg, signPSS(t, rsaKey, msg, 0), notVerified},
		{
			"PSS with the longest salt", publicDER(rsaKey), pss, raw, msg,
			signPSS(t, rsaKey, msg, rsa.PSSSaltLengthAuto), notVerified,
		},
		{
			"a digest", publicDER(rsaKey), pss, digest, digestOf(pss, raw, msg),
			signLocally(rsaKey, pss, digest, digestOf(pss, raw, msg)), verifies,
		},
		{"another message", publicDER(rsaKey), pss, raw, []byte("n"), signLocally(rsaKey, pss, raw, msg), notVerified},
		{"ECDSA in DER", publicDER(eccKey), ecdsa256, raw, msg, eccSig, verifies},
		{"ECDSA raw r||s", publicDER(eccKey), ecdsa256, raw, msg, rawECDSA(t, eccSig, 32), notVerified},
		{"ECDSA as RSA", publicDER(eccKey), pss, raw, msg, eccSig, notVerified},
		{"no signature", publicDER(eccKey), ecdsa256, raw, msg, nil, noSignature},
		{"no public key", nil, ecdsa256, raw, msg, eccSig, noPublicKey},
		{"a public key that does not parse", []byte("x"), ecdsa256, raw, msg, eccSig, badPublicKey},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, verifyLocally(tt.givePub, tt.giveAlg, tt.giveKind, tt.giveMsg, tt.giveSig))
		})
	}
}

// signPSS signs msg under RSASSA_PSS_SHA_384 with a salt of salt bytes, or
// as long as fits for rsa.PSSSaltLengthAuto: a salt AWS's scheme, as long as
// the hash, does not use.
func signPSS(t *testing.T, key *rsa.PrivateKey, msg []byte, salt int) []byte {
	t.Helper()

	alg := types.SigningAlgorithmSpecRsassaPssSha384
	h := signingHash(alg)

	sig, err := rsa.SignPSS(rand.Reader, key, h, digestOf(alg, types.MessageTypeRaw, msg),
		&rsa.PSSOptions{SaltLength: salt, Hash: h})
	require.NoError(t, err)

	return sig
}

// Test_verifyK1 checks the harness's own secp256k1 verification: a DER
// signature verifies, and the same signature raw, under another digest, under
// another key or with s outside the order does not. Test_kmsMatrixFacts checks
// it against gostack's signer.
func Test_verifyK1(t *testing.T) {
	g := k1Point{k1Gx, k1Gy}
	d, k := big.NewInt(0x5eed), big.NewInt(0xbeef)
	pub := k1Mul(g, d)
	digest := digestOf(types.SigningAlgorithmSpecEcdsaSha256, types.MessageTypeRaw, []byte("m"))

	// s = k⁻¹(e + r·d) mod n, r the x of k·G (SEC 1, 4.1.3)
	r := new(big.Int).Mod(k1Mul(g, k).X, k1N)
	s := new(big.Int).Mul(r, d)
	s.Add(s, new(big.Int).SetBytes(digest)).Mul(s, new(big.Int).ModInverse(k, k1N)).Mod(s, k1N)

	der, err := asn1.Marshal(ecdsaSig{R: r, S: s})
	require.NoError(t, err)

	uncompressed := append(append([]byte{pointUncompressed}, pub.X.FillBytes(make([]byte, k1Size))...),
		pub.Y.FillBytes(make([]byte, k1Size))...)
	parsed, ok := parseK1Point(uncompressed)
	require.True(t, ok)

	compressed := append([]byte{byte(pointEven + pub.Y.Bit(0))}, pub.X.FillBytes(make([]byte, k1Size))...)
	fromCompressed, ok := parseK1Point(compressed)
	require.True(t, ok)
	assert.Equal(t, 0, fromCompressed.Y.Cmp(pub.Y))

	beyond, err := asn1.Marshal(ecdsaSig{R: r, S: new(big.Int).Add(s, k1N)})
	require.NoError(t, err)

	assert.True(t, verifyK1(parsed, digest, der))
	assert.False(t, verifyK1(parsed, digest, rawECDSA(t, der, k1Size)))
	other := digestOf(types.SigningAlgorithmSpecEcdsaSha256, types.MessageTypeRaw, []byte("n"))
	assert.False(t, verifyK1(parsed, other, der))
	assert.False(t, verifyK1(k1Mul(g, big.NewInt(2)), digest, der))
	assert.False(t, verifyK1(parsed, digest, beyond))

	// ecdsa.VerifyASN1 refuses both: bytes after the SEQUENCE, and an
	// element after S inside it, which encoding/asn1 alone skips.
	assert.False(t, verifyK1(parsed, digest, append(slices.Clone(der), 0)), "a byte after the SEQUENCE")

	inside, err := asn1.Marshal(struct{ R, S, T *big.Int }{r, s, big.NewInt(1)})
	require.NoError(t, err)
	assert.False(t, verifyK1(parsed, digest, inside), "an element after S")

	_, ok = parseK1Point(append([]byte{pointUncompressed}, make([]byte, 2*k1Size)...))
	assert.False(t, ok, "(0, 0) is not on the curve")
}

// rawECDSA is a DER ECDSA signature as r||s, each size bytes.
func rawECDSA(t *testing.T, der []byte, size int) []byte {
	t.Helper()

	var sig ecdsaSig

	_, err := asn1.Unmarshal(der, &sig)
	require.NoError(t, err)

	out := make([]byte, 2*size)
	sig.R.FillBytes(out[:size])
	sig.S.FillBytes(out[size:])

	return out
}

// Test_keyWrapPad checks RFC 5649 key wrap with padding against the RFC's
// two examples.
func Test_keyWrapPad(t *testing.T) {
	kek := hexBytes(t, "5840df6e29b02af1ab493b705bf16ea1ae8338f4dcc176a8")

	// The RFC wraps under AES-192; keyWrapPad takes any AES key.
	assert.Equal(t, hexBytes(t, "138bdeaa9b8fa7fc61f97742e72248ee5ae6ae5360d1ae6a5f54f373fa543b6a"),
		keyWrapPad(kek, hexBytes(t, "c37b7e6492584340bed12207808941155068f738")))
	assert.Equal(t, hexBytes(t, "afbeb0f07dfbf5419200f2ccb50bb24f"), keyWrapPad(kek, hexBytes(t, "466f7250617369")))
}

func hexBytes(t *testing.T, s string) []byte {
	t.Helper()

	out, err := hex.DecodeString(s)
	require.NoError(t, err)

	return out
}

// factsAre checks that every fact among calls is one of want.
func factsAre(t *testing.T, calls []Call, want ...string) {
	t.Helper()

	facts := factsOf(calls)
	require.NotEmpty(t, facts)

	for name, got := range facts {
		assert.Contains(t, want, got, name)
	}
}

// Test_kmsMatrixFacts checks that gostack's signatures verify against its
// public keys and its shared secrets are the ECDH secret, by the matrix's
// facts, on a few key specs: RSA_3072 and RSA_4096 make slow keys.
func Test_kmsMatrixFacts(t *testing.T) {
	for _, name := range []string{
		matrixName(types.KeySpecRsa2048, types.KeyUsageTypeSignVerify),
		matrixName(types.KeySpecEccNistP256, types.KeyUsageTypeSignVerify),
		matrixName(types.KeySpecEccSecgP256k1, types.KeyUsageTypeSignVerify),
		matrixName(types.KeySpecEccNistP384, types.KeyUsageTypeKeyAgreement),
	} {
		t.Run(name, func(t *testing.T) { factsAre(t, runKMSCase(t, name), verifies, matches) })
	}
}

// Test_kmsPolicyEnforcement checks that no key policy or grant constraint
// refuses a call: every call of the case succeeds.
func Test_kmsPolicyEnforcement(t *testing.T) {
	calls := runKMSCase(t, "kms/policy/enforcement")
	require.NotEmpty(t, calls)

	for _, c := range calls {
		assert.Nil(t, c.Answer.Error, "%s %v", c.Op, c.Request)
	}
}

// Test_kmsCrossCases runs the cross cases on two in-process gostacks: each
// side's facts hold, and on each side the Cross step makes calls, every one of
// which reads the other side's answers successfully but the Decrypt that
// leaves out the encryption context.
func Test_kmsCrossCases(t *testing.T) {
	a, b := newSide("a", newServer(t, nil)), newSide("b", newServer(t, nil))
	c := services[serviceKMS].build(corpusOptions{}).filter(regexp.MustCompile("^kms/cross/"))
	require.Len(t, c.cases, 4)

	for _, cs := range c.cases {
		t.Run(cs.Name, func(t *testing.T) {
			require.NotNil(t, cs.Cross)

			// marks is where each session's calls stood when its Cross began.
			var mu sync.Mutex

			marks := map[*Session]int{}
			wrapped := *cs
			wrapped.Cross = func(ctx context.Context, s, peer *Session) {
				mu.Lock()
				marks[s] = len(s.calls)
				mu.Unlock()
				cs.Cross(ctx, s, peer)
			}

			sa, sb := newSession(a, serviceKMS), newSession(b, serviceKMS)
			callsA, callsB := runPair(t.Context(), &wrapped, sa, sb)

			for name, side := range map[string]struct {
				s     *Session
				calls []Call
			}{"a": {sa, callsA}, "b": {sb, callsB}} {
				factsAre(t, side.calls, verifies, matches, "24h")
				require.Contains(t, marks, side.s, name)

				var crossed int

				for _, c := range side.calls[marks[side.s]:] {
					if c.Op == opFact {
						continue
					}

					crossed++

					if c.Op == opDecrypt && !strings.Contains(compact(c.Request), "EncryptionContext") &&
						!strings.Contains(compact(c.Request), "KeyId") {
						require.NotNil(t, c.Answer.Error, "%s: %v", name, c.Request)
						assert.Equal(t, "InvalidCiphertextException", c.Answer.Error.Code)

						continue
					}

					require.Nil(t, c.Answer.Error, "%s: %s %v", name, c.Op, c.Request)

					if out, ok := c.Answer.Output.(map[string]any); ok && out["SignatureValid"] != nil {
						assert.Equal(t, true, out["SignatureValid"], "%s: %v", name, c.Request)
					}
				}

				assert.Positive(t, crossed, "%s: the Cross step made no call", name)
			}
		})
	}
}

// Test_kmsWrongScheme checks that a side whose signatures are in another
// scheme than the algorithm names is caught by the matrix's facts, whichever
// side it is, though its own Sign and Verify agree with each other.
func Test_kmsWrongScheme(t *testing.T) {
	const filter = "^kms/matrix/(RSA_2048|ECC_NIST_P256)/SIGN_VERIFY$"

	for _, tt := range []struct {
		name string
		a, b func(http.Handler) http.Handler
	}{
		{"on a", wrongScheme, nil},
		{"on b", nil, wrongScheme},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := runAgainst(t, serviceKMS, newServer(t, tt.a), newServer(t, tt.b), filter, 0)
			require.NotEmpty(t, v.New)

			var schemes []string

			for _, d := range v.New {
				require.Equal(t, opFact, d.Op, "%s: only the facts differ, %v", d.ID, d.Paths)

				for _, alg := range []string{"RSASSA_PSS_SHA_256", "RSASSA_PSS_SHA_512", "ECDSA_SHA_256"} {
					if strings.Contains(compact(d.Request), alg+" ") {
						schemes = append(schemes, alg)
					}
				}
			}

			assert.Subset(t, schemes, []string{"RSASSA_PSS_SHA_256", "RSASSA_PSS_SHA_512", "ECDSA_SHA_256"})
		})
	}
}

// wrongScheme makes a server sign in the wrong scheme and keep its own Sign
// and Verify consistent: an RSASSA_PSS algorithm signs and verifies as
// PKCS #1 v1.5, though the answer names PSS, and an ECDSA signature on a
// P-256 key is answered as raw r||s and read back from it.
func wrongScheme(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Amz-Target")
		if !strings.HasSuffix(target, "."+opSign) && !strings.HasSuffix(target, "."+opVerify) {
			next.ServeHTTP(w, r)

			return
		}

		body, _ := io.ReadAll(r.Body)

		var in map[string]any
		if json.Unmarshal(body, &in) != nil {
			next.ServeHTTP(w, r)

			return
		}

		alg, _ := in["SigningAlgorithm"].(string)
		if hash, ok := strings.CutPrefix(alg, "RSASSA_PSS_"); ok {
			in["SigningAlgorithm"] = "RSASSA_PKCS1_V1_5_" + hash
		}

		if sig, ok := in["Signature"].(string); ok && strings.HasPrefix(alg, "ECDSA_") {
			in["Signature"] = base64.StdEncoding.EncodeToString(derECDSA(sig))
		}

		body, _ = json.Marshal(in)
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))

		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)

		out := rec.Body.Bytes()

		var answer map[string]any
		if json.Unmarshal(out, &answer) == nil && rec.Code == http.StatusOK {
			if _, ok := answer["SigningAlgorithm"]; ok {
				answer["SigningAlgorithm"] = alg
			}

			if sig, ok := answer["Signature"].(string); ok && strings.HasPrefix(alg, "ECDSA_") {
				answer["Signature"] = base64.StdEncoding.EncodeToString(rawFromDER(sig))
			}

			out, _ = json.Marshal(answer)
		}

		maps.Copy(w.Header(), rec.Header())
		w.Header().Del("Content-Length")
		w.WriteHeader(rec.Code)
		_, _ = w.Write(out)
	})
}

// p256Size is a P-256 scalar's length, which a raw r||s signature holds twice.
const p256Size = 32

// rawFromDER is a base64 DER ECDSA signature as raw r||s.
func rawFromDER(b64 string) []byte {
	der, _ := base64.StdEncoding.DecodeString(b64)

	var sig ecdsaSig

	_, err := asn1.Unmarshal(der, &sig)
	if err != nil {
		return der
	}

	out := make([]byte, 2*p256Size)
	sig.R.FillBytes(out[:p256Size])
	sig.S.FillBytes(out[p256Size:])

	return out
}

// derECDSA is a base64 raw r||s signature as DER, or the bytes as they are
// when they are not one.
func derECDSA(b64 string) []byte {
	raw, _ := base64.StdEncoding.DecodeString(b64)
	if len(raw) != 2*p256Size {
		return raw
	}

	der, err := asn1.Marshal(ecdsaSig{
		R: new(big.Int).SetBytes(raw[:p256Size]), S: new(big.Int).SetBytes(raw[p256Size:]),
	})
	if err != nil {
		return raw
	}

	return der
}
