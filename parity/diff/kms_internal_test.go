package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/kylecannon/gostack/internal/service"
	gostackkms "github.com/kylecannon/gostack/internal/service/kms"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ = serveGostack(serviceKMS, func() gostackServices {
	return gostackServices{regs: []service.Registration{gostackkms.New(func(string) {}).Registration()}}
})

// Test_kmsLabels checks that a key id is written as its CreateKey call's
// label, and that an answer naming a case's other key differs.
func Test_kmsLabels(t *testing.T) {
	const (
		first = "11111111-2222-3333-4444-555555555555"
		other = "66666666-7777-8888-9999-aaaaaaaaaaaa"
		mrk   = "mrk-0123456789abcdef0123456789abcdef"
	)

	l := labels{first: labelOf("key", 1), mrk: labelOf("key", 3)}

	assert.Equal(t, "arn:aws:kms:us-east-1:000000000000:key/<key@#1>", kmsMessage(l, keyARN(region, first)))
	assert.Equal(t, "mrk-<key@#3> and "+normalized+" and "+noKey,
		kmsMessage(l, mrk+" and "+other+" and "+noKey), "an id no call created is normalized; noKey is kept")
	assert.Equal(t, normalized, kmsMessage(nil, first), "with no labels every key id is normalized")

	t.Run("a DescribeKey that names the case's other key differs", func(t *testing.T) {
		v := runAgainst(t, serviceKMS, newServer(t, nil), newServer(t, swapKeys(opDescribeKey)), "^kms/alias/crud$", 0)

		require.NotEmpty(t, v.New)
		assert.True(t, slices.ContainsFunc(v.New, func(d *Difference) bool {
			return d.Op == opDescribeKey && slices.Contains(d.Paths, ".Output.KeyMetadata.KeyId")
		}), "DescribeKey of the alias after UpdateAlias answers the first key on b")
	})

	t.Run("a ReEncrypt that names its source key as the destination differs", func(t *testing.T) {
		v := runAgainst(t, serviceKMS, newServer(t, nil), newServer(t, swapKeys(opReEncrypt)), "^kms/crypto/re-encrypt$", 0)

		require.NotEmpty(t, v.New)
		assert.True(t, slices.ContainsFunc(v.New, func(d *Difference) bool {
			return d.Op == opReEncrypt && slices.Contains(d.Paths, ".Output.KeyId")
		}), "ReEncrypt to the second key answers the first key on b")
	})
}

// swapKeys answers the first key a run created wherever an answer to op names
// the second: for DescribeKey, a server whose UpdateAlias left the alias on
// its old key; for ReEncrypt, one that names the source key as the
// destination.
func swapKeys(op string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler { return swapped(next, op) }
}

func swapped(next http.Handler, op string) http.Handler {
	var (
		mu  sync.Mutex
		ids []string
	)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)

		body := rec.Body.Bytes()
		target := r.Header.Get("X-Amz-Target")

		mu.Lock()

		switch {
		case strings.HasSuffix(target, "."+opCreateKey):
			var out map[string]map[string]any
			if json.Unmarshal(body, &out) == nil {
				if id, ok := out["KeyMetadata"]["KeyId"].(string); ok {
					ids = append(ids, id)
				}
			}
		case strings.HasSuffix(target, "."+op) && len(ids) >= 2:
			body = bytes.ReplaceAll(body, []byte(ids[1]), []byte(ids[0]))
		default:
		}

		mu.Unlock()

		maps.Copy(w.Header(), rec.Header())
		w.Header().Del("Content-Length")
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	})
}

// runKMSCase runs the one KMS case name names on an in-process gostack, as
// side a, and answers its calls.
func runKMSCase(t *testing.T, name string) []Call {
	t.Helper()

	sd := newSide("a", newServer(t, nil))
	c := services[serviceKMS].build(corpusOptions{}).filter(regexp.MustCompile("^" + regexp.QuoteMeta(name) + "$"))
	require.Len(t, c.cases, 1)

	return newSession(sd, serviceKMS).run(t.Context(), c.cases[0])
}

// factsOf answers the facts among calls, by name.
func factsOf(calls []Call) map[string]any {
	out := map[string]any{}

	for _, c := range calls {
		if c.Op == opFact {
			req, _ := c.Request.(map[string]any)
			name, _ := req["fact"].(string)
			out[name] = c.Answer.Output
		}
	}

	return out
}

// Test_kmsDataKeyFacts checks that the data key case records, on one side,
// that every data key, the GenerateDataKeyWithoutPlaintext key and the
// ReEncrypt result decrypt to what they should, and that a ciphertext that
// does not hold what it should is told apart.
func Test_kmsDataKeyFacts(t *testing.T) {
	facts := factsOf(runKMSCase(t, "kms/crypto/data-key"))

	require.Len(t, facts, 6)

	for name, got := range facts {
		assert.Equal(t, "matches", got, name)
	}

	sd := newSide("a", newServer(t, nil))
	s := newSession(sd, serviceKMS)
	id := createKey(t.Context(), s, &kms.CreateKeyInput{})
	blob := encrypt(t.Context(), s, &kms.EncryptInput{KeyId: aws.String(id), Plaintext: []byte("p")})

	assert.Equal(t, "matches", decryptsTo(t.Context(), s, blob, []byte("p"), 0))
	assert.Equal(t, "differs", decryptsTo(t.Context(), s, blob, []byte("q"), 0))
	assert.Equal(t, "matches", decryptsTo(t.Context(), s, blob, nil, 1))
	assert.Equal(t, "differs", decryptsTo(t.Context(), s, blob, nil, 32))
	assert.Equal(t, "InvalidCiphertextException", decryptsTo(t.Context(), s, []byte("not a ciphertext"), nil, 32))
	assert.Equal(t, "no ciphertext", decryptsTo(t.Context(), s, nil, nil, 32))
}

// Test_kmsDeletionFact checks that the deletion case records that a seven day
// window puts the DeletionDate about seven days after the call, and that a
// date outside a day of slack is told apart.
func Test_kmsDeletionFact(t *testing.T) {
	facts := factsOf(runKMSCase(t, "kms/key/state/deletion"))

	assert.Equal(t, map[string]any{
		"ScheduleKeyDeletion PendingWindowInDays=7 deletes about 7 days after the call": "about 7 days",
	}, facts)

	at := time.Now()
	in := func(d time.Duration) *kms.ScheduleKeyDeletionOutput {
		return &kms.ScheduleKeyDeletionOutput{DeletionDate: aws.Time(at.Add(d))}
	}

	assert.Equal(t, "about 7 days", deletionIn(in(7*day+time.Hour), at))
	assert.Equal(t, "720h0m0s after the call", deletionIn(in(30*day), at))
	assert.Equal(t, "no DeletionDate", deletionIn(nil, at))
}

// Test_kmsVerifyRefused checks that gostack refuses the three Verify calls
// of the sign case that must fail, after the signature they reuse was made.
func Test_kmsVerifyRefused(t *testing.T) {
	calls := runKMSCase(t, "kms/crypto/sign")

	var signs []Call

	for _, c := range calls {
		if c.Op == opSign {
			signs = append(signs, c)
		}
	}

	require.NotEmpty(t, signs)
	require.Nil(t, signs[0].Answer.Error, "the RSASSA_PSS signature the negative calls reuse")

	require.GreaterOrEqual(t, len(calls), 3)

	for _, c := range calls[len(calls)-3:] {
		require.Equal(t, opVerify, c.Op)
		require.NotNil(t, c.Answer.Error, "%v", c.Request)
		assert.Equal(t, "KMSInvalidSignatureException", c.Answer.Error.Code, "%v", c.Request)
	}
}

// The members the byte count test names.
const (
	memberPlaintext = "Plaintext"
	memberMac       = "Mac"
)

// Test_kmsByteCounts checks that random bytes compare by length: a data key
// of 64 bytes and one of 32 differ, two of 32 do not.
func Test_kmsByteCounts(t *testing.T) {
	sixtyFour := map[string]any{memberPlaintext: base64.StdEncoding.EncodeToString(make([]byte, 64))}
	thirtyTwo := map[string]any{memberPlaintext: base64.StdEncoding.EncodeToString(make([]byte, 32))}

	assert.Equal(t, map[string]any{memberPlaintext: "<64 bytes>"}, normalize(serviceKMS, opGenDataKey, sixtyFour))
	assert.Equal(t, map[string]any{memberPlaintext: "<32 bytes>"}, normalize(serviceKMS, opGenRandom, thirtyTwo))
	assert.Equal(t, map[string]any{memberMac: "<32 bytes>"},
		normalize(serviceKMS, opGenerateMac, map[string]any{memberMac: base64.StdEncoding.EncodeToString(make([]byte, 32))}))
	assert.Equal(t, map[string]any{memberMac: normalized},
		normalize(serviceKMS, opVerifyMac, map[string]any{memberMac: "AAAA"}), "VerifyMac's MAC is random bytes in a request")
	assert.Equal(t, map[string]any{memberPlaintext: "cA=="},
		normalize(serviceKMS, opDecrypt, map[string]any{memberPlaintext: "cA=="}), "Decrypt's plaintext is compared")
}

// Test_registerIn checks that a second registration of one name, or of one
// client options type, is refused.
func Test_registerIn(t *testing.T) {
	m := map[string]*harnessService{}
	registerIn(m, &harnessService{name: "x", options: reflect.TypeFor[kms.Options]()})
	registerIn(m, &harnessService{name: "z"})

	assert.Panics(t, func() { registerIn(m, &harnessService{name: "x"}) })
	assert.Panics(t, func() { registerIn(m, &harnessService{name: "y", options: reflect.TypeFor[kms.Options]()}) })
	assert.Len(t, m, 2)
}
