package iam

import (
	"context"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/kylecannon/gostack/internal/account"
	api "github.com/kylecannon/gostack/internal/api/iam"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/request"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/store"
)

// stateRegion is the region under which an account's State is kept. IAM is
// global, so every region of an account reaches the same one.
const stateRegion = "global"

// Provider implements the role, policy, user and access key operations of IAM.
// Every other operation answers 501, because it embeds api.Unimplemented.
type Provider struct {
	api.Unimplemented

	states *store.Bundle[State]
	// now is the clock, replaced in tests.
	now func() time.Time
	// parity reports PARITY_AWS_ACCESS_KEY_ID, which picks the prefix of the
	// access keys CreateAccessKey issues and how a key decodes to its account.
	parity func() bool
}

var _ api.Handler = (*Provider)(nil)

// New returns a Provider with nothing stored. parity reports the
// PARITY_AWS_ACCESS_KEY_ID setting each time it is called, so an update
// through /_localstack/config takes effect; nil means false.
func New(parity func() bool) *Provider {
	if parity == nil {
		parity = func() bool { return false }
	}

	return &Provider{states: store.NewBundle(newState, (*State).reset), now: time.Now, parity: parity}
}

// Registration describes IAM to the gateway: the generated dispatcher in front
// of p and the lifecycle of its state.
func (p *Provider) Registration() service.Registration {
	return service.Registration{
		Metadata: api.Metadata,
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
	"CreateRole":              true,
	"DeleteRole":              true,
	"PutRolePolicy":           true,
	"DeleteRolePolicy":        true,
	"AttachRolePolicy":        true,
	"DetachRolePolicy":        true,
	"TagRole":                 true,
	"UntagRole":               true,
	"CreatePolicy":            true,
	"DeletePolicy":            true,
	"CreatePolicyVersion":     true,
	"DeletePolicyVersion":     true,
	"SetDefaultPolicyVersion": true,
	"TagPolicy":               true,
	"UntagPolicy":             true,
	"CreateUser":              true,
	"DeleteUser":              true,
	"CreateAccessKey":         true,
	"DeleteAccessKey":         true,
}

// mutating is the persistence rule of IAM: only the operations it implements
// that change state mark it dirty.
func mutating(operation string) bool {
	return mutatingOperations[operation]
}

// Reset empties the State of an account in place. The States are kept in the
// region "global", so a reset of one region leaves them; a reset of every
// region, or of "global", empties them. An empty account matches every one.
func (p *Provider) Reset(accountID, region string) {
	p.states.Reset(accountID, region)
}

// serve runs a call through the generated dispatcher, which answers a request
// that leaves out a required member with ValidationError before it reaches p.
func (p *Provider) serve(w http.ResponseWriter, rc *request.Context) {
	api.ServeValidated(p, w, rc)
}

// call is what an operation needs of the request: the account, the partition
// of its region and the account's State.
type call struct {
	account   string
	partition string
	state     *State
	now       time.Time
}

// callOf returns the call the gateway put in ctx. An account that is not valid
// UTF-8 gets an empty State nothing else reaches, so it never becomes a key a
// snapshot would write as U+FFFD.
func (p *Provider) callOf(ctx context.Context) (call, error) {
	rc, ok := request.From(ctx)
	if !ok {
		return call{}, awserr.Internal("the request context is missing")
	}

	state := newState(rc.AccountID, stateRegion)
	if utf8.ValidString(rc.AccountID) {
		state = p.states.Get(rc.AccountID, stateRegion)
	}

	return call{
		account:   rc.AccountID,
		partition: account.Partition(rc.Region),
		state:     state,
		now:       p.now().UTC(),
	}, nil
}

// arn is the ARN of a resource of kind ("role" or "policy") at path in the
// call's account.
func (c *call) arn(kind, path, name string) string {
	return "arn:" + c.partition + ":iam::" + c.account + ":" + kind + path + name
}

// sender is a client error with the given code and status 400.
func sender(code, message string) *awserr.Error {
	return &awserr.Error{Code: code, Message: message, StatusCode: http.StatusBadRequest, Fault: awserr.FaultSender}
}

// validationError is moto's ValidationError.
func validationError(message string) *awserr.Error {
	return sender("ValidationError", message)
}

// defaultMaxItems is how many entries a listing returns when MaxItems is not
// given, as moto's.
const defaultMaxItems = 100

// page cuts the entries a listing walks at its Marker and MaxItems, as moto
// pages: the marker is the index of the first entry the page holds. It returns
// the page, and the marker of the next one, nil on the last.
func page[T any](entries []T, marker *string, maxItems *int32) ([]T, *string, error) {
	start := 0

	if marker != nil && *marker != "" {
		n, err := strconv.Atoi(*marker)
		if err != nil || n < 0 {
			return nil, nil, validationError("Invalid Marker: " + *marker)
		}

		start = min(n, len(entries))
	}

	limit := defaultMaxItems
	if maxItems != nil && *maxItems > 0 {
		limit = int(*maxItems)
	}

	end := min(start+limit, len(entries))

	out := make([]T, end-start)
	copy(out, entries[start:end])

	if end >= len(entries) {
		return out, nil, nil
	}

	return out, new(strconv.Itoa(end)), nil
}

// deref is the string s points to, or "".
func deref(s *string) string {
	if s == nil {
		return ""
	}

	return *s
}
