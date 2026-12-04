package ses

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	api "github.com/kylecannon/gostack/internal/api/ses"
)

const (
	maxPolicyName     = 64
	maxPolicyLength   = 4096
	maxPoliciesPerID  = 20
	maxPoliciesPerGet = 20
)

var policyNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// errSendingPaused is what a send answers while the account's sending is off.
func errSendingPaused() error {
	return api.NewAccountSendingPausedException("Sending paused for this account.")
}

// identityName is the identity an operation names: the identity itself, or the
// identity part of its ARN, arn:aws:ses:region:account:identity/name.
func identityName(s string) string {
	if strings.HasPrefix(s, "arn:") {
		if _, name, ok := strings.Cut(s, ":identity/"); ok {
			return name
		}
	}

	return s
}

// requireIdentity refuses an identity that is not verified, nor its domain.
// The caller holds s.mu.
func (s *State) requireIdentity(name string) error {
	if !s.verified(name) {
		return invalidParameter("Identity '" + name + "' does not exist.")
	}

	return nil
}

// PutIdentityPolicy stores a policy under a name, replacing one of that name.
// The policy must be a json document of at most 4096 characters, and an
// identity holds at most 20.
func (p *Provider) PutIdentityPolicy(
	ctx context.Context, in *api.PutIdentityPolicyInput,
) (*api.PutIdentityPolicyOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name, policy := deref(in.PolicyName), deref(in.Policy)

	if !policyNamePattern.MatchString(name) || len(name) > maxPolicyName {
		return nil, invalidParameter("Invalid policy name: " + name +
			". Names are 1 to 64 characters of letters, digits, '_' and '-'.")
	}

	if policy == "" || len(policy) > maxPolicyLength || !json.Valid([]byte(policy)) {
		return nil, api.NewInvalidPolicyException("Invalid policy document.")
	}

	identity := identityName(deref(in.Identity))
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	err = s.requireIdentity(identity)
	if err != nil {
		return nil, err
	}

	set := s.policies[identity]
	if _, exists := set[name]; !exists && len(set) >= maxPoliciesPerID {
		return nil, api.NewLimitExceededException("Identity " + identity + " already has the maximum of 20 policies.")
	}

	if set == nil {
		set = map[string]string{}
		s.policies[identity] = set
	}

	set[name] = policy

	return &api.PutIdentityPolicyOutput{}, nil
}

// GetIdentityPolicies answers the named policies of an identity; a name that
// holds none is left out.
func (p *Provider) GetIdentityPolicies(
	ctx context.Context, in *api.GetIdentityPoliciesInput,
) (*api.GetIdentityPoliciesOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	if len(in.PolicyNames) > maxPoliciesPerGet {
		return nil, validationError("1 validation error detected: Value at 'policyNames' failed to satisfy " +
			"constraint: Member must have length less than or equal to 20")
	}

	identity := identityName(deref(in.Identity))
	s := c.state

	s.mu.RLock()
	defer s.mu.RUnlock()

	err = s.requireIdentity(identity)
	if err != nil {
		return nil, err
	}

	out := map[string]string{}

	for _, name := range in.PolicyNames {
		if policy, ok := s.policies[identity][name]; ok {
			out[name] = policy
		}
	}

	return &api.GetIdentityPoliciesOutput{Policies: out}, nil
}

// ListIdentityPolicies lists the policy names of an identity, sorted.
func (p *Provider) ListIdentityPolicies(
	ctx context.Context, in *api.ListIdentityPoliciesInput,
) (*api.ListIdentityPoliciesOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	identity := identityName(deref(in.Identity))
	s := c.state

	s.mu.RLock()
	defer s.mu.RUnlock()

	err = s.requireIdentity(identity)
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(s.policies[identity]))
	for name := range s.policies[identity] {
		names = append(names, name)
	}

	slices.Sort(names)

	return &api.ListIdentityPoliciesOutput{PolicyNames: names}, nil
}

// DeleteIdentityPolicy removes a policy of a verified identity. One that does not exist is no error.
func (p *Provider) DeleteIdentityPolicy(
	ctx context.Context, in *api.DeleteIdentityPolicyInput,
) (*api.DeleteIdentityPolicyOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	identity := identityName(deref(in.Identity))
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	err = s.requireIdentity(identity)
	if err != nil {
		return nil, err
	}

	delete(s.policies[identity], deref(in.PolicyName))

	if len(s.policies[identity]) == 0 {
		delete(s.policies, identity)
	}

	return &api.DeleteIdentityPolicyOutput{}, nil
}

// SetIdentityDkimEnabled turns DKIM signing of a verified identity on or off.
func (p *Provider) SetIdentityDkimEnabled(
	ctx context.Context, in *api.SetIdentityDkimEnabledInput,
) (*api.SetIdentityDkimEnabledOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name := identityName(deref(in.Identity))
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	err = s.requireIdentity(name)
	if err != nil {
		return nil, err
	}

	s.dkim[name] = isTrue(in.DkimEnabled)

	return &api.SetIdentityDkimEnabledOutput{}, nil
}

// GetAccountSendingEnabled answers whether the account may send, true until
// UpdateAccountSendingEnabled turns it off.
func (p *Provider) GetAccountSendingEnabled(
	ctx context.Context, _ *api.GetAccountSendingEnabledInput,
) (*api.GetAccountSendingEnabledOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	return &api.GetAccountSendingEnabledOutput{Enabled: new(!c.state.sendingPaused)}, nil
}

// UpdateAccountSendingEnabled turns sending on or off for the account and
// region; every send answers AccountSendingPausedException while it is off.
func (p *Provider) UpdateAccountSendingEnabled(
	ctx context.Context, in *api.UpdateAccountSendingEnabledInput,
) (*api.UpdateAccountSendingEnabledOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	c.state.sendingPaused = !isTrue(in.Enabled)
	c.state.mu.Unlock()

	return &api.UpdateAccountSendingEnabledOutput{}, nil
}
