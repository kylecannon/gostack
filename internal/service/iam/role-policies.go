package iam

import (
	"cmp"
	"context"
	"slices"
	"strings"

	api "github.com/kylecannon/gostack/internal/api/iam"
)

// PutRolePolicy embeds a policy in a role, or replaces the one of that name.
func (p *Provider) PutRolePolicy(ctx context.Context, in *api.PutRolePolicyInput) (*api.PutRolePolicyOutput, error) {
	err := validate(
		text("RoleName", in.RoleName, &roleNameRule),
		text("PolicyName", in.PolicyName, &policyNameRule),
	)
	if err != nil {
		return nil, err
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	// The document is checked before the lock, so a large one does not hold
	// the account's other calls up; a missing role still answers first, as
	// moto looks the role up before it reads the document.
	document := deref(in.PolicyDocument)
	malformed := checkPolicy(document)

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	r, err := c.state.role(deref(in.RoleName))
	if err != nil {
		return nil, err
	}

	if malformed != nil {
		return nil, malformed
	}

	name := deref(in.PolicyName)
	if i := r.inline(name); i >= 0 {
		r.Inline[i].Document = document
	} else {
		r.Inline = append(r.Inline, inlinePolicy{Name: name, Document: document})
	}

	return &api.PutRolePolicyOutput{}, nil
}

// GetRolePolicy returns a policy embedded in a role.
func (p *Provider) GetRolePolicy(ctx context.Context, in *api.GetRolePolicyInput) (*api.GetRolePolicyOutput, error) {
	err := validate(
		text("RoleName", in.RoleName, &roleNameRule),
		text("PolicyName", in.PolicyName, &policyNameRule),
	)
	if err != nil {
		return nil, err
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	roleName := deref(in.RoleName)

	r, err := c.state.role(roleName)
	if err != nil {
		return nil, err
	}

	name := deref(in.PolicyName)

	i := r.inline(name)
	if i < 0 {
		return nil, api.NewNoSuchEntityException("Policy Document " + name + " not attached to role " + roleName)
	}

	return &api.GetRolePolicyOutput{
		RoleName:       new(r.Name),
		PolicyName:     new(name),
		PolicyDocument: new(encodeDocument(r.Inline[i].Document)),
	}, nil
}

// DeleteRolePolicy removes a policy embedded in a role.
func (p *Provider) DeleteRolePolicy(
	ctx context.Context, in *api.DeleteRolePolicyInput,
) (*api.DeleteRolePolicyOutput, error) {
	err := validate(
		text("RoleName", in.RoleName, &roleNameRule),
		text("PolicyName", in.PolicyName, &policyNameRule),
	)
	if err != nil {
		return nil, err
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	r, err := c.state.role(deref(in.RoleName))
	if err != nil {
		return nil, err
	}

	name := deref(in.PolicyName)

	i := r.inline(name)
	if i < 0 {
		return nil, api.NewNoSuchEntityException("The role policy with name " + name + " cannot be found.")
	}

	r.Inline = slices.Delete(r.Inline, i, i+1)

	return &api.DeleteRolePolicyOutput{}, nil
}

// ListRolePolicies lists the names of the policies embedded in a role, in the
// order they were first put, as moto keeps them.
func (p *Provider) ListRolePolicies(
	ctx context.Context, in *api.ListRolePoliciesInput,
) (*api.ListRolePoliciesOutput, error) {
	err := validate(
		text("RoleName", in.RoleName, &roleNameRule),
		number("MaxItems", in.MaxItems, &maxItemsRule),
	)
	if err != nil {
		return nil, err
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	r, err := c.state.role(deref(in.RoleName))
	if err != nil {
		return nil, err
	}

	names := make([]string, len(r.Inline))
	for i := range r.Inline {
		names[i] = r.Inline[i].Name
	}

	cut, next, err := page(names, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}

	return &api.ListRolePoliciesOutput{PolicyNames: cut, IsTruncated: new(next != nil), Marker: next}, nil
}

// AttachRolePolicy attaches a managed policy to a role. A customer managed
// policy has to exist. An AWS managed one is attached by its ARN alone: gostack
// holds none of their documents, and LocalStack, which does, attaches any of
// them.
func (p *Provider) AttachRolePolicy(
	ctx context.Context, in *api.AttachRolePolicyInput,
) (*api.AttachRolePolicyOutput, error) {
	err := validate(text("RoleName", in.RoleName, &roleNameRule))
	if err != nil {
		return nil, err
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.PolicyArn)
	err = checkPolicyArn(arn)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	pol, found := c.state.policies[arn]
	if !found && !isAWSManaged(arn) {
		return nil, api.NewNoSuchEntityException("Policy " + arn + " does not exist or is not attachable.")
	}

	r, err := c.state.role(deref(in.RoleName))
	if err != nil {
		return nil, err
	}

	if r.attached(arn) >= 0 {
		return &api.AttachRolePolicyOutput{}, nil
	}

	a := attachmentOf(arn)
	if pol != nil {
		a = attachment{Arn: arn, Name: pol.Name, Path: pol.Path}
		pol.Attachments++
	}

	r.Attached = append(r.Attached, a)

	return &api.AttachRolePolicyOutput{}, nil
}

// DetachRolePolicy detaches a managed policy from a role. A policy deleted
// while attached is still detached, as LocalStack's detach_role_policy reads
// the role's attachments only.
func (p *Provider) DetachRolePolicy(
	ctx context.Context, in *api.DetachRolePolicyInput,
) (*api.DetachRolePolicyOutput, error) {
	err := validate(text("RoleName", in.RoleName, &roleNameRule))
	if err != nil {
		return nil, err
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.PolicyArn)

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	r, err := c.state.role(deref(in.RoleName))
	if err != nil {
		return nil, err
	}

	i := r.attached(arn)
	if i < 0 {
		return nil, api.NewNoSuchEntityException("Policy " + arn + " was not found.")
	}

	r.Attached = slices.Delete(r.Attached, i, i+1)

	if pol, found := c.state.policies[arn]; found && pol.Attachments > 0 {
		pol.Attachments--
	}

	return &api.DetachRolePolicyOutput{}, nil
}

// ListAttachedRolePolicies lists the managed policies attached to a role under
// a path prefix, ordered by name as moto orders them.
func (p *Provider) ListAttachedRolePolicies(
	ctx context.Context, in *api.ListAttachedRolePoliciesInput,
) (*api.ListAttachedRolePoliciesOutput, error) {
	err := validate(
		text("RoleName", in.RoleName, &roleNameRule),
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

	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	r, err := c.state.role(deref(in.RoleName))
	if err != nil {
		return nil, err
	}

	matched := make([]attachment, 0, len(r.Attached))

	for _, a := range r.Attached {
		if strings.HasPrefix(a.Path, prefix) {
			matched = append(matched, a)
		}
	}

	slices.SortStableFunc(matched, func(a, b attachment) int { return cmp.Compare(a.Name, b.Name) })

	cut, next, err := page(matched, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}

	attached := make([]api.AttachedPolicy, len(cut))
	for i, a := range cut {
		attached[i] = api.AttachedPolicy{PolicyName: new(a.Name), PolicyArn: new(a.Arn)}
	}

	return &api.ListAttachedRolePoliciesOutput{
		AttachedPolicies: attached, IsTruncated: new(next != nil), Marker: next,
	}, nil
}

// attachmentOf reads the name and path of a policy from its ARN:
// arn:<partition>:iam::<account>:policy<path><name>.
func attachmentOf(arn string) attachment {
	_, resource, _ := strings.Cut(arn, ":policy")

	cut := strings.LastIndexByte(resource, '/')

	return attachment{Arn: arn, Name: resource[cut+1:], Path: resource[:cut+1]}
}
