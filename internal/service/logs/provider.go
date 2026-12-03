package logs

import (
	"context"
	"iter"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kylecannon/gostack/internal/account"
	logsapi "github.com/kylecannon/gostack/internal/api/logs"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/request"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/store"
)

// Provider implements log groups, log streams and their events. Every other
// operation answers 501, because it embeds logsapi.Unimplemented.
type Provider struct {
	logsapi.Unimplemented

	states *store.Bundle[State]
	// now is the clock, replaced in tests.
	now func() time.Time
}

var _ logsapi.Handler = (*Provider)(nil)

// New returns a Provider with no log groups.
func New() *Provider {
	return &Provider{states: store.NewBundle(newState, (*State).reset), now: time.Now}
}

// Registration describes CloudWatch Logs to the gateway: the generated
// dispatcher in front of p and the lifecycle of its state.
func (p *Provider) Registration() service.Registration {
	return service.Registration{
		Metadata: logsapi.Metadata,
		Serve:    p.serve,
		Mutating: mutating,
		Persist:  p,
		Reset:    p.Reset,
		Handler:  p,
	}
}

// mutatingOperations are the operations that change state. Every other one,
// the reads and the 501s, leaves it as it was.
var mutatingOperations = map[string]bool{
	"CreateLogGroup":        true,
	"DeleteLogGroup":        true,
	"CreateLogStream":       true,
	"DeleteLogStream":       true,
	"PutLogEvents":          true,
	"PutRetentionPolicy":    true,
	"DeleteRetentionPolicy": true,
	"TagLogGroup":           true,
	"UntagLogGroup":         true,
	"TagResource":           true,
	"UntagResource":         true,
}

// mutating is the persistence rule of CloudWatch Logs: only the operations it
// implements that change state mark it dirty.
func mutating(operation string) bool {
	return mutatingOperations[operation]
}

// Reset empties the state of an account and region in place. An empty account
// or region matches every one, as in store.Bundle.Reset.
func (p *Provider) Reset(accountID, region string) {
	p.states.Reset(accountID, region)
}

// serve runs a call through the generated dispatcher.
func (p *Provider) serve(w http.ResponseWriter, rc *request.Context) {
	logsapi.Serve(p, w, rc)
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
	account string
	region  string
	state   *State
}

// callOf returns the call the gateway put in ctx.
func (p *Provider) callOf(ctx context.Context) (call, error) {
	rc, ok := request.From(ctx)
	if !ok {
		return call{}, awserr.Internal("the request context is missing")
	}

	return call{account: rc.AccountID, region: rc.Region, state: p.stateAt(rc.AccountID, rc.Region)}, nil
}

// millis is the clock's time in milliseconds since the epoch.
func (p *Provider) millis() int64 {
	return p.now().UnixMilli()
}

// groupARN is a log group's ARN as logGroupArn gives it, without the ":*" that
// the describe output's arn ends in.
func groupARN(accountID, region, name string) string {
	return "arn:" + account.Partition(region) + ":logs:" + region + ":" + accountID + ":log-group:" + name
}

// streamARN is a log stream's ARN.
func streamARN(accountID, region, groupName, name string) string {
	return groupARN(accountID, region, groupName) + ":log-stream:" + name
}

// groupRef is the account, region and name a log group ARN names.
type groupRef struct {
	accountID, region, name string
}

// arnFields is the count of the colon-separated fields of an ARN: arn,
// partition, service, region, account and resource.
const arnFields = 6

// groupFromARN reads a log group ARN, with or without the trailing ":*".
func groupFromARN(arn string) (groupRef, bool) {
	parts := strings.SplitN(arn, ":", arnFields)
	if len(parts) != arnFields || parts[0] != "arn" || parts[2] != "logs" {
		return groupRef{}, false
	}

	name, found := strings.CutPrefix(parts[5], "log-group:")
	if !found {
		return groupRef{}, false
	}

	name = strings.TrimSuffix(name, ":*")
	if name == "" || strings.Contains(name, ":") {
		return groupRef{}, false
	}

	return groupRef{accountID: parts[4], region: parts[3], name: name}, true
}

// Errors whose text AWS gives.
var (
	errGroupMissing  = logsapi.NewResourceNotFoundException("The specified log group does not exist.")
	errStreamMissing = logsapi.NewResourceNotFoundException("The specified log stream does not exist.")
	errBadToken      = logsapi.NewInvalidParameterException("The specified nextToken is invalid.")
)

// missing is the error for a required member the request left out.
func missing(member string) error {
	return logsapi.NewInvalidParameterException("1 validation error detected: Value null at '" + member +
		"' failed to satisfy constraint: Member must not be null")
}

// tooShort is the error for a name member sent empty, below the length of 1
// the API reference sets.
// refuseEmpty refuses an empty value among values, the tag keys or list
// elements of member, which botocore gives a min length of 1 and the
// generated checks do not reach.
func refuseEmpty(member string, values iter.Seq[string]) error {
	for value := range values {
		if value == "" {
			return tooShort(member)
		}
	}

	return nil
}

func tooShort(member string) error {
	return invalid(member, "", "Member must have length greater than or equal to 1")
}

// invalid is the error for a member whose value breaks a constraint.
func invalid(member, value, constraint string) error {
	return logsapi.NewInvalidParameterException("1 validation error detected: Value '" + value + "' at '" +
		member + "' failed to satisfy constraint: " + constraint)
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

// lookupGroup returns the group named name. The caller holds the State's lock.
func (s *State) lookupGroup(name string) (*group, error) {
	g := s.groups[name]
	if g == nil {
		return nil, errGroupMissing
	}

	return g, nil
}

// groupName returns the group a request names by logGroupName or by
// logGroupIdentifier, a name or an ARN. Exactly one of them must be set.
func groupName(name, identifier *string, both error) (string, error) {
	switch {
	case name != nil && identifier != nil:
		return "", both
	case name != nil:
		return *name, nil
	case identifier == nil:
		return "", logsapi.NewInvalidParameterException("Should provide either name or ARN, but not both.")
	}

	if ref, ok := groupFromARN(*identifier); ok {
		return ref.name, nil
	}

	return *identifier, nil
}

// nameAndARN is the text of the error for a request that sets both logGroupName and
// logGroupIdentifier.
const nameAndARN = "LogGroup name and LogGroup ARN are mutually exclusive parameters."
