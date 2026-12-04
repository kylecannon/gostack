package ses

import (
	"context"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/kylecannon/gostack/internal/account"
	api "github.com/kylecannon/gostack/internal/api/ses"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/request"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/store"
)

// Provider implements SES v1. The operations it does not implement answer 501
// through the embedded Unimplemented.
type Provider struct {
	api.Unimplemented

	states *store.Bundle[State]
	// mailbox holds every message sent, for the whole process.
	mailbox *mailbox
	// client publishes event destinations' events to SNS through the gateway.
	client *inproc.Client
	// now is the clock, replaced in tests.
	now func() time.Time
}

var _ api.Handler = (*Provider)(nil)

// New returns a Provider with no identities and an empty mailbox.
func New() *Provider {
	return &Provider{
		states:  store.NewBundle(newState, (*State).reset),
		mailbox: newMailbox(),
		client:  inproc.New(),
		now:     time.Now,
	}
}

// Registration describes SES to the gateway.
func (p *Provider) Registration() service.Registration {
	return service.Registration{
		Metadata:       api.Metadata,
		Serve:          p.serve,
		Mutating:       mutating,
		Persist:        p,
		Reset:          p.Reset,
		Bind:           p.client.Bind,
		Handler:        p,
		DeveloperMount: p.mountDeveloperAPI,
	}
}

// readOperations are the implemented operations that change nothing a
// snapshot keeps. Every other operation, the 501s included, is treated as a
// write: a 501 changes nothing, so marking it costs one needless save at most.
var readOperations = map[string]bool{
	"DescribeActiveReceiptRuleSet":        true,
	"DescribeConfigurationSet":            true,
	"DescribeReceiptRule":                 true,
	"DescribeReceiptRuleSet":              true,
	"GetAccountSendingEnabled":            true,
	"GetIdentityPolicies":                 true,
	"ListIdentityPolicies":                true,
	"ListReceiptFilters":                  true,
	"GetIdentityDkimAttributes":           true,
	"GetIdentityMailFromDomainAttributes": true,
	"GetIdentityNotificationAttributes":   true,
	"GetIdentityVerificationAttributes":   true,
	"GetSendQuota":                        true,
	"GetSendStatistics":                   true,
	"GetTemplate":                         true,
	"ListConfigurationSets":               true,
	"ListIdentities":                      true,
	"ListReceiptRuleSets":                 true,
	"ListTemplates":                       true,
	"ListVerifiedEmailAddresses":          true,
	"TestRenderTemplate":                  true,
}

// mutating is the persistence rule of SES. The sends are writes: they move the
// sending counters.
func mutating(operation string) bool {
	return !readOperations[operation]
}

// Reset empties the state of an account and region in place. An empty account
// or region matches every one, as in store.Bundle.Reset. The mailbox is not
// per account and stays, as LocalStack's EMAILS does.
func (p *Provider) Reset(accountID, region string) {
	p.states.Reset(accountID, region)
}

// serve runs a call through the generated dispatcher.
func (p *Provider) serve(w http.ResponseWriter, rc *request.Context) {
	api.Serve(p, w, rc)
}

// stateAt returns the State of an account and region. A place that is not
// valid UTF-8 gets an empty State nothing else reaches, so it never becomes a
// key a snapshot would write as U+FFFD.
func (p *Provider) stateAt(accountID, region string) *State {
	if !utf8.ValidString(accountID) || !utf8.ValidString(region) {
		return newState(accountID, region)
	}

	return p.states.Get(accountID, region)
}

// call is what an operation needs of the request: its place and its State.
type call struct {
	account   string
	region    string
	partition string
	state     *State
}

// callOf returns the call the gateway put in ctx.
func (p *Provider) callOf(ctx context.Context) (call, error) {
	rc, ok := request.From(ctx)
	if !ok {
		return call{}, awserr.Internal("the request context is missing")
	}

	return call{
		account: rc.AccountID, region: rc.Region, partition: account.Partition(rc.Region),
		state: p.stateAt(rc.AccountID, rc.Region),
	}, nil
}

// invalidParameter is moto's and LocalStack's InvalidParameterValue, which the
// SES model does not declare.
func invalidParameter(message string) *awserr.Error {
	return &awserr.Error{
		Code: "InvalidParameterValue", Message: message, StatusCode: http.StatusBadRequest,
		Fault: awserr.FaultSender,
	}
}

// validationError is moto's ValidationError.
func validationError(message string) *awserr.Error {
	return &awserr.Error{
		Code: "ValidationError", Message: message, StatusCode: http.StatusBadRequest, Fault: awserr.FaultSender,
	}
}

// deref is the string p points to, or "".
func deref(p *string) string {
	if p == nil {
		return ""
	}

	return *p
}

// isTrue reports whether b is set and true.
func isTrue(b *bool) bool {
	return b != nil && *b
}
