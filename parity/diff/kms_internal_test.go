package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
		v := runAgainst(t, serviceKMS, newServer(t, nil), newServer(t, swapKeys), "^kms/alias/crud$", 0)

		require.NotEmpty(t, v.New)
		assert.True(t, slices.ContainsFunc(v.New, func(d *Difference) bool {
			return d.Op == opDescribeKey && slices.Contains(d.Paths, ".Output.KeyMetadata.KeyId")
		}), "DescribeKey of the alias after UpdateAlias answers the first key on b")
	})
}

// swapKeys answers the first key a run created wherever a DescribeKey answer
// names the second: a server whose UpdateAlias left the alias on its old key.
func swapKeys(next http.Handler) http.Handler {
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
		case strings.HasSuffix(target, "."+opDescribeKey) && len(ids) >= 2:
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

// Test_kmsDataKeyFact checks that the data key case records, on one side,
// that the data key's ciphertext decrypts to the plaintext returned with it.
func Test_kmsDataKeyFact(t *testing.T) {
	sd := newSide("a", newServer(t, nil))
	c := services[serviceKMS].build(corpusOptions{}).filter(regexp.MustCompile("^kms/crypto/data-key$"))
	require.Len(t, c.cases, 1)

	calls := newSession(sd, serviceKMS).run(t.Context(), c.cases[0])
	last := calls[len(calls)-1]

	assert.Equal(t, opFact, last.Op)
	assert.Equal(t, "matches", last.Answer.Output)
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

// Test_registerIn checks that a second registration of one name is refused.
func Test_registerIn(t *testing.T) {
	m := map[string]*harnessService{}
	registerIn(m, &harnessService{name: "x"})

	assert.Panics(t, func() { registerIn(m, &harnessService{name: "x"}) })
	assert.Len(t, m, 1)
}
