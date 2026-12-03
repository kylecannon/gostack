package account

import (
	"crypto/rand"
	"encoding/base32"
	"strconv"
	"strings"
)

const (
	// Default is the account of every call that names no other.
	Default = "000000000000"

	accountDigits = 12
	// minKeyLength is the shortest access key ID that carries an encoded
	// account.
	minKeyLength = 20
	// encodedStart and encodedEnd bound the base32 account part of an access
	// key ID; the character after it selects the account's lowest bit.
	encodedStart = 4
	encodedEnd   = 12
	// accountOffset is int.from_bytes(base32.b32decode(b"QAAAAAAA"), "big"), the
	// encoding of account 000000000000.
	accountOffset = 549755813888
	// maxAccount is the largest 12-digit account.
	maxAccount = 999999999999
	// base32Alphabet is the RFC 4648 alphabet, in code order.
	base32Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	// oddAccountFrom is the index in base32Alphabet from which the character
	// after the account part marks an odd account.
	oddAccountFrom = 16
	// accountsPerStep is how many accounts one step of the encoded part covers;
	// the character after the part picks one of the two.
	accountsPerStep = 2
	bitsPerByte     = 8
	// encodedBytes is the length of the account part before base32.
	encodedBytes = 5
	// keyTailLength is the length of the random tail after the account part and
	// the character that holds its lowest bit.
	keyTailLength = 7
)

// The prefixes of the access key IDs that carry an account. LocalStack issues
// the L ones; PARITY_AWS_ACCESS_KEY_ID makes it issue the A ones a real AWS key
// has. An ...SIA key is temporary, from STS; an ...KIA key is an IAM user's.
const (
	PrefixLocalTemporary = "LSIA"
	PrefixLocalUser      = "LKIA"
	PrefixTemporary      = "ASIA"
	PrefixUser           = "AKIA"
)

// FromAccessKey returns the account that an access key ID stands for.
//
// A key of exactly 12 digits is the account itself. LocalStack tests that with
// re.match(r"\d{12}", key), which also accepts "123456789012abc" and returns
// the whole key as the account. No test relies on that, so a key with
// anything after the 12 digits falls through to the other rules here.
//
// A key of at least 20 characters starting with LSIA or LKIA always decodes to
// its account. ASIA and AKIA keys decode only when parity is set, which is
// PARITY_AWS_ACCESS_KEY_ID: otherwise they are production credentials and the
// default account applies. Every other key gets the default account.
//
//nolint:revive // flag-parameter: parity mirrors the PARITY_AWS_ACCESS_KEY_ID setting, it does not steer control flow.
func FromAccessKey(accessKeyID string, parity bool) string {
	if isAccountID(accessKeyID) {
		return accessKeyID
	}

	if len(accessKeyID) < minKeyLength {
		return Default
	}

	prefix := accessKeyID[:encodedStart]

	local := prefix == PrefixLocalTemporary || prefix == PrefixLocalUser
	production := prefix == PrefixTemporary || prefix == PrefixUser

	if local && !parity || production && parity {
		return decode(accessKeyID)
	}

	return Default
}

// NewAccessKeyID returns an access key ID of 20 characters that starts with
// prefix and that FromAccessKey decodes back to accountID, which must be 12
// digits: moto's generate_access_key_id_from_account_id. The account part is
// accountID/2 plus accountOffset in base32; the character after it is random
// within the half of the alphabet that holds the account's lowest bit, and the
// tail is random.
func NewAccessKeyID(accountID, prefix string) string {
	number, err := strconv.ParseInt(accountID, 10, 64)
	if err != nil || number < 0 {
		number = 0
	}

	half := uint64(number/accountsPerStep) + accountOffset //nolint:gosec // number is a non-negative account.

	var raw [encodedBytes]byte
	for i := range raw {
		raw[encodedBytes-1-i] = byte(half >> (bitsPerByte * i)) //nolint:gosec // takes the low byte on purpose.
	}

	var pick [1]byte

	_, _ = rand.Read(pick[:]) // crypto/rand.Read never returns an error.

	index := int(pick[0]) % oddAccountFrom
	if number%accountsPerStep == 1 {
		index += oddAccountFrom
	}

	return prefix + base32.StdEncoding.EncodeToString(raw[:]) + string(base32Alphabet[index]) +
		rand.Text()[:keyTailLength]
}

func isAccountID(s string) bool {
	if len(s) != accountDigits {
		return false
	}

	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}

	return true
}

// decode extracts the account from an access key ID of at least 20 characters,
// or returns Default when the key does not decode to one.
func decode(accessKeyID string) string {
	part, err := base32.StdEncoding.DecodeString(accessKeyID[encodedStart:encodedEnd])
	if err != nil {
		return Default
	}

	var encoded int64
	for _, b := range part {
		encoded = encoded<<bitsPerByte | int64(b)
	}

	account := accountsPerStep * (encoded - accountOffset)

	index := strings.IndexByte(base32Alphabet, accessKeyID[encodedEnd])
	if index < 0 {
		return Default
	}

	if index >= oddAccountFrom {
		account++
	}

	if account < 0 || account > maxAccount {
		return Default
	}

	return format(account)
}

// format writes account as 12 digits, zero padded.
func format(account int64) string {
	digits := strconv.FormatInt(account, 10)

	return strings.Repeat("0", accountDigits-len(digits)) + digits
}
