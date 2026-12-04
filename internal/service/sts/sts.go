// Package sts is the STS service. It issues temporary credentials whose access
// key IDs carry the account, so that every later call made with them reaches
// the gateway as that account, and it answers GetCallerIdentity for them.
package sts

import (
	"net/http"
	"strings"
	"time"

	"github.com/kylecannon/gostack/internal/account"
	api "github.com/kylecannon/gostack/internal/api/sts"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/request"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/store"
)

// sessionRegion is the region under which a session is stored. Credentials
// work in every region, so they live in one.
const sessionRegion = "global"

// accessKeyIDLength is the length of an access key ID that carries an account.
const accessKeyIDLength = 20

// Provider implements the operations of STS. The operations it does not
// implement answer 501 through the embedded Unimplemented.
type Provider struct {
	api.Unimplemented

	// parity reports PARITY_AWS_ACCESS_KEY_ID, which picks the prefix of the
	// access keys it issues.
	parity func() bool
	now    func() time.Time
	// sessions holds the credentials issued for each account that name an
	// identity of their own.
	sessions *store.Bundle[sessions]
	// client reads a role's RoleId from IAM through the gateway. The gateway
	// binds it to its handler before it serves.
	client *inproc.Client
	// users returns the IAM user an access key of an account belongs to, its
	// UserId and ARN. UseUsers sets it; nil finds none.
	users func(accountID, accessKeyID string) (userID, arn string, found bool)
}

var _ api.Handler = (*Provider)(nil)

// New returns STS with no sessions. parity reports the PARITY_AWS_ACCESS_KEY_ID
// setting each time it is called, so an update through /_localstack/config
// takes effect; nil means false.
func New(parity func() bool) *Provider {
	if parity == nil {
		parity = func() bool { return false }
	}

	return &Provider{
		parity:   parity,
		now:      time.Now,
		sessions: store.NewBundle(func(string, string) *sessions { return newSessions() }, (*sessions).clear),
		client:   inproc.New(),
	}
}

// UseUsers makes GetCallerIdentity answer for the access key of an IAM user
// with that user, as moto's get_caller_identity does. It is called once,
// before the gateway serves.
func (p *Provider) UseUsers(users func(accountID, accessKeyID string) (userID, arn string, found bool)) {
	p.users = users
}

// Registration describes STS to the gateway.
func (p *Provider) Registration() service.Registration {
	return service.Registration{
		Metadata: api.Metadata,
		Serve:    p.serve,
		// STS keeps no state that persistence saves.
		Mutating: func(string) bool { return false },
		// The sessions are kept in the region "global", so a reset of one region
		// leaves them; a reset of every region, or of "global", empties them.
		Reset:   p.sessions.Reset,
		Bind:    p.client.Bind,
		Handler: p,
	}
}

// SecretOf returns the secret access key of a live session that an AssumeRole
// call issued, looked up in the account its access key ID decodes to. S3 checks
// a URL such a session presigned with it: moto registers the key of every
// assumed role with IAM, and LocalStack's S3 reads the secret from there.
func (p *Provider) SecretOf(accessKeyID string) (string, bool) {
	if !hasPrefix(accessKeyID, account.PrefixLocalTemporary, account.PrefixTemporary) {
		return "", false
	}

	accountID := account.FromAccessKey(accessKeyID, p.parity())

	found, ok := p.sessions.Get(accountID, sessionRegion).get(accessKeyID, p.now())
	if !ok || found.secret == "" {
		return "", false
	}

	return found.secret, true
}

// hasPrefix reports whether an access key ID is long enough to carry an
// account and starts with one of prefixes.
func hasPrefix(accessKeyID string, prefixes ...string) bool {
	if len(accessKeyID) < accessKeyIDLength {
		return false
	}

	for _, prefix := range prefixes {
		if strings.HasPrefix(accessKeyID, prefix) {
			return true
		}
	}

	return false
}

// serve answers in XML, or in JSON for a caller whose Accept header asks for it.
func (p *Provider) serve(w http.ResponseWriter, rc *request.Context) {
	if acceptsJSON(rc.Request) {
		serveJSON(w, func(buffered http.ResponseWriter) { api.Serve(p, buffered, rc) })

		return
	}

	api.Serve(p, w, rc)
}
