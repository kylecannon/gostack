package account_test

import (
	"encoding/base32"
	"strconv"
	"testing"

	"github.com/kylecannon/gostack/internal/account"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	alphabet      = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	accountOffset = 549755813888

	zeroAccount = "000000000000"
	usEast1     = "us-east-1"
)

// accessKey builds an access key ID the way moto's
// generate_access_key_id_from_account_id does, so a vector can be made for any
// account.
func accessKey(t *testing.T, prefix string, accountID string) string {
	t.Helper()

	n, err := strconv.ParseInt(accountID, 10, 64)
	require.NoError(t, err)

	encoded := n/2 + accountOffset

	var raw [5]byte
	for i := len(raw) - 1; i >= 0; i-- {
		raw[i] = byte(encoded & 0xff)
		encoded >>= 8
	}

	middle := alphabet[0]
	if n%2 == 1 {
		middle = alphabet[16]
	}

	return prefix + base32.StdEncoding.EncodeToString(raw[:]) + string(middle) + "XXXXXXX"
}

// sign returns a SigV4 Authorization header for sqs.
func sign(key, region string) string {
	return "AWS4-HMAC-SHA256 Credential=" + key + "/20130524/" + region +
		"/sqs/aws4_request, SignedHeaders=host, Signature=abc"
}

func Test_NewAccessKeyID(t *testing.T) {
	tests := []struct {
		name       string
		giveID     string
		givePrefix string
		giveParity bool
	}{
		{name: "zero", giveID: zeroAccount, givePrefix: account.PrefixLocalTemporary},
		{name: "one, the first odd account", giveID: "000000000001", givePrefix: account.PrefixLocalTemporary},
		{name: "even", giveID: "123456789012", givePrefix: account.PrefixLocalUser},
		{name: "odd", giveID: "123456789013", givePrefix: account.PrefixLocalUser},
		{name: "the largest", giveID: "999999999999", givePrefix: account.PrefixLocalTemporary},
		{name: "even under parity", giveID: "000000000002", givePrefix: account.PrefixTemporary, giveParity: true},
		{name: "odd under parity", giveID: "000000000003", givePrefix: account.PrefixUser, giveParity: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The tail and the marker character are random, so go round many times.
			for range 200 {
				key := account.NewAccessKeyID(tt.giveID, tt.givePrefix)

				assert.Len(t, key, 20)
				assert.Equal(t, tt.givePrefix, key[:4])
				assert.Equal(t, tt.giveID, account.FromAccessKey(key, tt.giveParity), key)
				// With the other parity the key must not decode.
				assert.Equal(t, account.Default, account.FromAccessKey(key, !tt.giveParity), key)
			}
		})
	}
}

func Test_FromAccessKey(t *testing.T) {
	tests := []struct {
		name       string
		giveKey    string
		giveParity bool
		want       string
	}{
		// Vectors from the docstring of extract_account_id_from_access_key_id in
		// aws/accounts.py.
		{name: "ASIA zero account, parity", giveKey: "ASIAQAAAAAAAGMKEM7X5", giveParity: true, want: zeroAccount},
		{name: "AKIA 123456789012, parity", giveKey: "AKIARZPUZDIKGB2VALC4", giveParity: true, want: "123456789012"},
		{name: "AKIA zero account, parity", giveKey: "AKIAQAAAAAAALX6GRE2E", giveParity: true, want: zeroAccount},
		{name: "AKIA 123456789012, no parity", giveKey: "AKIARZPUZDIKGB2VALC4", want: zeroAccount},
		{name: "ASIA 123456789012, no parity", giveKey: accessKey(t, "ASIA", "123456789012"), want: zeroAccount},
		{name: "LKIA even account", giveKey: accessKey(t, "LKIA", "123456789012"), want: "123456789012"},
		{name: "LSIA odd account", giveKey: accessKey(t, "LSIA", "123456789013"), want: "123456789013"},
		{name: "LSIA highest account", giveKey: accessKey(t, "LSIA", "999999999999"), want: "999999999999"},
		{name: "LSIA account 1", giveKey: accessKey(t, "LSIA", "000000000001"), want: "000000000001"},
		{
			name:       "LKIA under parity is not decoded",
			giveKey:    accessKey(t, "LKIA", "123456789012"),
			giveParity: true,
			want:       zeroAccount,
		},
		{
			name:       "ASIA odd account, parity",
			giveKey:    accessKey(t, "ASIA", "424242424243"),
			giveParity: true,
			want:       "424242424243",
		},
		{name: "twelve digits", giveKey: "123456789012", want: "123456789012"},
		{name: "twelve digits, parity", giveKey: "123456789012", giveParity: true, want: "123456789012"},
		{name: "twelve zero digits", giveKey: zeroAccount, want: zeroAccount},
		{name: "eleven digits", giveKey: "12345678901", want: zeroAccount},
		{name: "twelve digits then letters is not an account", giveKey: "123456789012abc", want: zeroAccount},
		{name: "unicode digits are not digits", giveKey: "١٢٣٤٥٦٧٨٩٠١٢", want: zeroAccount},
		{name: "test", giveKey: "test", want: zeroAccount},
		{name: "no key", giveKey: "", want: zeroAccount},
		{name: "unknown prefix", giveKey: "ABCDQAAAAAAAGMKEM7X5", giveParity: true, want: zeroAccount},
		{name: "short LKIA", giveKey: "LKIAQAAAAAAAGMKEM7X", want: zeroAccount},
		{name: "base32 part with a bad character", giveKey: "LKIAQAAAA1AAGMKEM7X5", want: zeroAccount},
		{name: "lower case base32 part", giveKey: "LKIAqaaaaaaaGMKEM7X5", want: zeroAccount},
		{name: "bad character after the account part", giveKey: "LKIAQAAAAAAA1MKEM7X5", want: zeroAccount},
		{name: "below the account offset", giveKey: "LKIAAAAAAAAAGMKEM7X5", want: zeroAccount},
		{name: "above the highest account", giveKey: "LKIA77777777GMKEM7X5", want: zeroAccount},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, account.FromAccessKey(tt.giveKey, tt.giveParity))
		})
	}
}

func Test_RewriteRegion(t *testing.T) {
	got := account.RewriteRegion(sign("K", "xx-south-1"), usEast1)

	assert.Equal(t, sign("K", usEast1), got)
	assert.Equal(t, "no scope", account.RewriteRegion("no scope", usEast1))
}

func Test_KnownRegion(t *testing.T) {
	assert.True(t, account.KnownRegion(usEast1))
	assert.True(t, account.KnownRegion("eu-central-2"))
	assert.False(t, account.KnownRegion("aws-global"))
	assert.False(t, account.KnownRegion("xx-south-1"))
	assert.False(t, account.KnownRegion(""))
}
