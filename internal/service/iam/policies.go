package iam

import (
	"cmp"
	"context"
	"crypto/rand"
	"regexp"
	"slices"
	"strconv"
	"strings"

	api "github.com/kylecannon/gostack/internal/api/iam"
	"github.com/kylecannon/gostack/internal/protocol"
)

const (
	// maxPolicyVersions is how many versions a managed policy keeps.
	maxPolicyVersions = 5

	policyIDPrefix = "A"
	policyIDLength = 20

	scopeAWS   = "AWS"
	scopeLocal = "Local"
)

// versionIDPattern is the pattern a policy version ID matches, as moto's
// set_default_policy_version checks it.
var versionIDPattern = regexp.MustCompile(`^v[1-9][0-9]*(\.[A-Za-z0-9-]*)?$`)

// newPolicyID returns the ID of a policy as moto's random_policy_id makes it:
// "A" and 20 upper-case letters and digits.
func newPolicyID() string {
	return policyIDPrefix + rand.Text()[:policyIDLength]
}

// policy returns the customer managed policy arn names. The caller holds the
// lock.
func (s *State) policy(arn string) (*policy, error) {
	pol, found := s.policies[arn]
	if !found {
		return nil, api.NewNoSuchEntityException("Policy " + arn + " not found")
	}

	return pol, nil
}

// policyView is what a policy answers with.
type policyView struct {
	// description leaves Description in when the policy has one.
	description bool
	// tags leaves the tags in when the policy has some.
	tags bool
}

// view is pol in the API's shape. The caller holds the lock.
func (pol *policy) view(v policyView) *api.Policy {
	out := &api.Policy{
		PolicyName:                    new(pol.Name),
		PolicyId:                      new(pol.ID),
		Arn:                           new(pol.Arn),
		Path:                          new(pol.Path),
		DefaultVersionId:              new(pol.DefaultVersion),
		AttachmentCount:               new(int32(pol.Attachments)), //nolint:gosec // at most the roles of one account.
		PermissionsBoundaryUsageCount: new(int32(0)),
		IsAttachable:                  new(true),
		CreateDate:                    &protocol.Time{Time: pol.Created},
		UpdateDate:                    &protocol.Time{Time: pol.Updated},
	}

	if v.description && pol.Description != "" {
		out.Description = new(pol.Description)
	}

	if v.tags {
		out.Tags = apiTags(pol.Tags)
	}

	return out
}

// versionView is v of pol in the API's shape, without the document, which
// only GetPolicyVersion returns.
func (pol *policy) versionView(v *policyVersion) *api.PolicyVersion {
	return &api.PolicyVersion{
		VersionId:        new(v.ID),
		IsDefaultVersion: new(v.ID == pol.DefaultVersion),
		CreateDate:       &protocol.Time{Time: v.Created},
	}
}

// CreatePolicy stores a customer managed policy with its first version, v1.
func (p *Provider) CreatePolicy(ctx context.Context, in *api.CreatePolicyInput) (*api.CreatePolicyOutput, error) {
	err := validate(
		text("PolicyName", in.PolicyName, &policyNameRule),
		text("Path", in.Path, &policyPathRule),
		text("Description", in.Description, &policyDescriptionRule),
	)
	if err != nil {
		return nil, err
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	document := deref(in.PolicyDocument)
	err = checkPolicy(document)
	if err != nil {
		return nil, err
	}

	tags, err := checkTags(in.Tags)
	if err != nil {
		return nil, err
	}

	name, policyPath := deref(in.PolicyName), path(in.Path)
	pol := &policy{
		ID:             newPolicyID(),
		Name:           name,
		Path:           policyPath,
		Arn:            c.arn("policy", policyPath, name),
		Description:    deref(in.Description),
		Created:        c.now,
		Updated:        c.now,
		DefaultVersion: "v1",
		NextVersion:    2, //nolint:mnd // the version after v1.
		Versions:       []policyVersion{{ID: "v1", Document: document, Created: c.now}},
		Tags:           tags,
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	if _, found := c.state.policies[pol.Arn]; found {
		return nil, api.NewEntityAlreadyExistsException(
			"A policy called " + name + " already exists. Duplicate names are not allowed.")
	}

	// A role keeps a policy deleted while attached to it, so a policy made
	// again under that ARN starts attached to those roles.
	for _, r := range c.state.roles {
		if r.attached(pol.Arn) >= 0 {
			pol.Attachments++
		}
	}

	c.state.policies[pol.Arn] = pol

	// moto's CreatePolicy answer leaves out the description.
	return &api.CreatePolicyOutput{Policy: pol.view(policyView{tags: true})}, nil
}

// GetPolicy returns a customer managed policy. An AWS managed one is not
// found: gostack holds none of them.
func (p *Provider) GetPolicy(ctx context.Context, in *api.GetPolicyInput) (*api.GetPolicyOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	pol, err := c.state.policy(deref(in.PolicyArn))
	if err != nil {
		return nil, err
	}

	return &api.GetPolicyOutput{Policy: pol.view(policyView{description: true, tags: true})}, nil
}

// DeletePolicy removes a customer managed policy. As in LocalStack, a policy
// still attached is removed too, and the roles keep their attachments until
// they detach it.
func (p *Provider) DeletePolicy(ctx context.Context, in *api.DeletePolicyInput) (*api.DeletePolicyOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.PolicyArn)

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	if _, found := c.state.policies[arn]; !found {
		return nil, api.NewNoSuchEntityException("Policy " + arn + " was not found.")
	}

	delete(c.state.policies, arn)

	return &api.DeletePolicyOutput{}, nil
}

// ListPolicies lists the customer managed policies under a path prefix,
// ordered by name as moto orders them. The scope AWS lists none, since gostack
// holds no AWS managed policy.
func (p *Provider) ListPolicies(ctx context.Context, in *api.ListPoliciesInput) (*api.ListPoliciesOutput, error) {
	err := validate(
		text("PathPrefix", in.PathPrefix, &policyPathRule),
		number("MaxItems", in.MaxItems, &maxItemsRule),
	)
	if err != nil {
		return nil, err
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	prefix := path(in.PathPrefix)
	onlyAttached := in.OnlyAttached != nil && *in.OnlyAttached

	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	matched := make([]*policy, 0, len(c.state.policies))

	if deref(in.Scope) != scopeAWS {
		for _, pol := range c.state.policies {
			if strings.HasPrefix(pol.Path, prefix) && (!onlyAttached || pol.Attachments > 0) {
				matched = append(matched, pol)
			}
		}
	}

	slices.SortFunc(matched, func(a, b *policy) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Arn, b.Arn))
	})

	cut, next, err := page(matched, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}

	policies := make([]api.Policy, len(cut))
	for i, pol := range cut {
		policies[i] = *pol.view(policyView{})
	}

	return &api.ListPoliciesOutput{Policies: policies, IsTruncated: new(next != nil), Marker: next}, nil
}

// CreatePolicyVersion adds a version to a managed policy, at most five, and
// makes it the default when asked.
func (p *Provider) CreatePolicyVersion(
	ctx context.Context, in *api.CreatePolicyVersionInput,
) (*api.CreatePolicyVersionOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	document := deref(in.PolicyDocument)
	err = checkPolicy(document)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	pol, err := c.state.policy(deref(in.PolicyArn))
	if err != nil {
		return nil, err
	}

	if len(pol.Versions) >= maxPolicyVersions {
		return nil, api.NewLimitExceededException("A managed policy can have up to 5 versions. " +
			"Before you create a new version, you must delete an existing version.")
	}

	v := policyVersion{ID: "v" + strconv.Itoa(pol.NextVersion), Document: document, Created: c.now}
	pol.NextVersion++
	pol.Versions = append(pol.Versions, v)

	if in.SetAsDefault != nil && *in.SetAsDefault {
		pol.DefaultVersion = v.ID
		pol.Updated = c.now
	}

	return &api.CreatePolicyVersionOutput{PolicyVersion: pol.versionView(&v)}, nil
}

// GetPolicyVersion returns one version of a managed policy, with its document.
func (p *Provider) GetPolicyVersion(
	ctx context.Context, in *api.GetPolicyVersionInput,
) (*api.GetPolicyVersionOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	pol, err := c.state.policy(deref(in.PolicyArn))
	if err != nil {
		return nil, err
	}

	i := pol.version(deref(in.VersionId))
	if i < 0 {
		return nil, api.NewNoSuchEntityException("Policy version not found")
	}

	out := pol.versionView(&pol.Versions[i])
	out.Document = new(encodeDocument(pol.Versions[i].Document))

	return &api.GetPolicyVersionOutput{PolicyVersion: out}, nil
}

// ListPolicyVersions lists the versions of a managed policy, oldest first.
func (p *Provider) ListPolicyVersions(
	ctx context.Context, in *api.ListPolicyVersionsInput,
) (*api.ListPolicyVersionsOutput, error) {
	err := validate(number("MaxItems", in.MaxItems, &maxItemsRule))
	if err != nil {
		return nil, err
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	pol, err := c.state.policy(deref(in.PolicyArn))
	if err != nil {
		return nil, err
	}

	cut, next, err := page(pol.Versions, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}

	versions := make([]api.PolicyVersion, len(cut))
	for i := range cut {
		versions[i] = *pol.versionView(&cut[i])
	}

	return &api.ListPolicyVersionsOutput{Versions: versions, IsTruncated: new(next != nil), Marker: next}, nil
}

// DeletePolicyVersion removes a version of a managed policy that is not its
// default.
func (p *Provider) DeletePolicyVersion(
	ctx context.Context, in *api.DeletePolicyVersionInput,
) (*api.DeletePolicyVersionOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	pol, err := c.state.policy(deref(in.PolicyArn))
	if err != nil {
		return nil, err
	}

	id := deref(in.VersionId)
	if id == pol.DefaultVersion {
		return nil, api.NewDeleteConflictException("Cannot delete the default version of a policy.")
	}

	i := pol.version(id)
	if i < 0 {
		return nil, api.NewNoSuchEntityException("Policy not found")
	}

	pol.Versions = slices.Delete(pol.Versions, i, i+1)

	return &api.DeletePolicyVersionOutput{}, nil
}

// SetDefaultPolicyVersion makes a version the default of its managed policy.
func (p *Provider) SetDefaultPolicyVersion(
	ctx context.Context, in *api.SetDefaultPolicyVersionInput,
) (*api.SetDefaultPolicyVersionOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn, id := deref(in.PolicyArn), deref(in.VersionId)
	if !versionIDPattern.MatchString(id) {
		return nil, validationError("Value '" + id + "' at 'versionId' failed to satisfy constraint: " +
			`Member must satisfy regular expression pattern: v[1-9][0-9]*(\.[A-Za-z0-9-]*)?`)
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	pol, err := c.state.policy(arn)
	if err != nil {
		return nil, err
	}

	if pol.version(id) < 0 {
		return nil, api.NewNoSuchEntityException("Policy " + arn + " version " + id +
			" does not exist or is not attachable.")
	}

	pol.DefaultVersion = id
	pol.Updated = c.now

	return &api.SetDefaultPolicyVersionOutput{}, nil
}
