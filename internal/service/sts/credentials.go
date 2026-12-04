package sts

import (
	"crypto/rand"
	"time"

	"github.com/kylecannon/gostack/internal/account"
	api "github.com/kylecannon/gostack/internal/api/sts"
	"github.com/kylecannon/gostack/internal/protocol"
)

const (
	roleIDPrefix = "AROA"
	roleIDLength = 17

	secretKeyLength    = 40
	sessionTokenLength = 356
	// sessionTokenStart is the start of every session token moto issues.
	sessionTokenStart = "FQoGZXIvYXdzE" //nolint:gosec // a public prefix, not a credential.

	// base64Alphabet has 64 characters, so a random byte maps onto it with no bias.
	base64Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789/+"
	base64Mask     = 63

	// The default lifetimes of AssumeRole and of GetSessionToken, in seconds.
	defaultAssumeDuration = 3600
	defaultTokenDuration  = 43200
)

// newAccessKeyID returns a temporary access key ID that internal/account
// decodes to accountID, with the prefix PARITY_AWS_ACCESS_KEY_ID picks.
func (p *Provider) newAccessKeyID(accountID string) string {
	if p.parity() {
		return account.NewAccessKeyID(accountID, account.PrefixTemporary)
	}

	return account.NewAccessKeyID(accountID, account.PrefixLocalTemporary)
}

// newRoleID returns the ID of a role: AROA and 17 more characters.
func newRoleID() string {
	return roleIDPrefix + rand.Text()[:roleIDLength]
}

// newSecretKey returns a secret access key of 40 characters.
func newSecretKey() string {
	return randomBase64(secretKeyLength)
}

// newSessionToken returns a session token in the shape moto issues.
func newSessionToken() string {
	return sessionTokenStart + randomBase64(sessionTokenLength) + "="
}

func randomBase64(length int) string {
	raw := make([]byte, length)
	_, _ = rand.Read(raw) // crypto/rand.Read never returns an error.

	for i, b := range raw {
		raw[i] = base64Alphabet[b&base64Mask]
	}

	return string(raw)
}

// newCredentials issues credentials for accountID that expire after duration
// seconds, or after defaultSeconds when duration is nil.
func (p *Provider) newCredentials(accountID string, duration *int32, defaultSeconds int) *api.Credentials {
	seconds := defaultSeconds
	if duration != nil {
		seconds = int(*duration)
	}

	return &api.Credentials{
		AccessKeyId:     new(p.newAccessKeyID(accountID)),
		SecretAccessKey: new(newSecretKey()),
		SessionToken:    new(newSessionToken()),
		Expiration:      &protocol.Time{Time: p.now().Add(time.Duration(seconds) * time.Second).UTC()},
	}
}
