package iam

import (
	"cmp"
	"context"
	"crypto/rand"
	"slices"
	"strings"

	api "github.com/kylecannon/gostack/internal/api/iam"
	"github.com/kylecannon/gostack/internal/protocol"
)

const (
	// defaultMaxSessionDuration is the MaxSessionDuration of a role created
	// without one, in seconds.
	defaultMaxSessionDuration = 3600

	roleIDPrefix = "AROA"
	roleIDLength = 17

	permissionsBoundaryType = "PermissionsBoundaryPolicy"
)

// newRoleID returns the ID of a role: AROA and 17 more characters.
func newRoleID() string {
	return roleIDPrefix + rand.Text()[:roleIDLength]
}

// role returns the role named name. The caller holds the lock.
func (s *State) role(name string) (*role, error) {
	r, found := s.roles[name]
	if !found {
		return nil, api.NewNoSuchEntityException("Role " + name + " not found")
	}

	return r, nil
}

// roleView is what a role answers with. Each operation leaves out what AWS
// leaves out of it.
type roleView struct {
	// document leaves AssumeRolePolicyDocument in.
	document bool
	// maxSession leaves MaxSessionDuration in.
	maxSession bool
	// extras leaves in the tags, the permissions boundary and RoleLastUsed.
	extras bool
}

// view is r in the API's shape. The caller holds the lock.
func (r *role) view(v roleView) *api.Role {
	out := &api.Role{
		Path:       new(r.Path),
		RoleName:   new(r.Name),
		RoleId:     new(r.ID),
		Arn:        new(r.Arn),
		CreateDate: &protocol.Time{Time: r.Created},
	}

	if v.document {
		out.AssumeRolePolicyDocument = new(encodeDocument(r.AssumeRolePolicyDocument))
	}

	if r.Description != "" {
		out.Description = new(r.Description)
	}

	if v.maxSession {
		out.MaxSessionDuration = new(r.MaxSessionDuration)
	}

	if v.extras {
		out.Tags = apiTags(r.Tags)

		if r.PermissionsBoundary != "" {
			out.PermissionsBoundary = &api.AttachedPermissionsBoundary{
				PermissionsBoundaryType: new(permissionsBoundaryType),
				PermissionsBoundaryArn:  new(r.PermissionsBoundary),
			}
		}
	}

	return out
}

// CreateRole stores a role. Its trust policy has to be json, and nothing in it
// is checked further or enforced.
func (p *Provider) CreateRole(ctx context.Context, in *api.CreateRoleInput) (*api.CreateRoleOutput, error) {
	err := validate(
		text("Path", in.Path, &pathRule),
		text("RoleName", in.RoleName, &roleNameRule),
		text("Description", in.Description, &roleDescriptionRule),
		number("MaxSessionDuration", in.MaxSessionDuration, &maxSessionDurationRule),
	)
	if err != nil {
		return nil, err
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	document := deref(in.AssumeRolePolicyDocument)
	err = checkTrustPolicy(document)
	if err != nil {
		return nil, err
	}

	boundary := deref(in.PermissionsBoundary)
	if boundary != "" && !policyArnPattern.MatchString(boundary) {
		return nil, sender("InvalidParameterValue",
			"Value ("+boundary+") for parameter PermissionsBoundary is invalid.")
	}

	tags, err := checkTags(in.Tags)
	if err != nil {
		return nil, err
	}

	name, rolePath := deref(in.RoleName), path(in.Path)
	r := &role{
		ID:                       newRoleID(),
		Name:                     name,
		Path:                     rolePath,
		Arn:                      c.arn("role", rolePath, name),
		AssumeRolePolicyDocument: document,
		Description:              deref(in.Description),
		MaxSessionDuration:       cmp.Or(deref32(in.MaxSessionDuration), defaultMaxSessionDuration),
		PermissionsBoundary:      boundary,
		Created:                  c.now,
		Tags:                     tags,
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	if _, found := c.state.roles[name]; found {
		return nil, api.NewEntityAlreadyExistsException("Role with name " + name + " already exists.")
	}

	c.state.roles[name] = r

	// LocalStack's create_role leaves MaxSessionDuration out unless the request
	// set it, and RoleLastUsed out.
	return &api.CreateRoleOutput{
		Role: r.view(roleView{document: true, maxSession: in.MaxSessionDuration != nil, extras: true}),
	}, nil
}

// GetRole returns a role.
func (p *Provider) GetRole(ctx context.Context, in *api.GetRoleInput) (*api.GetRoleOutput, error) {
	err := validate(text("RoleName", in.RoleName, &roleNameRule))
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

	out := r.view(roleView{document: true, maxSession: true, extras: true})
	// No call is tracked, so the role has never been used: an empty element,
	// as AWS and moto answer for an unused role.
	out.RoleLastUsed = &api.RoleLastUsed{}

	return &api.GetRoleOutput{Role: out}, nil
}

// DeleteRole removes a role that has no policies left, as moto requires.
func (p *Provider) DeleteRole(ctx context.Context, in *api.DeleteRoleInput) (*api.DeleteRoleOutput, error) {
	err := validate(text("RoleName", in.RoleName, &roleNameRule))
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

	switch {
	case len(r.Attached) > 0:
		return nil, api.NewDeleteConflictException("Cannot delete entity, must detach all policies first.")
	case len(r.Inline) > 0:
		return nil, api.NewDeleteConflictException("Cannot delete entity, must delete policies first.")
	default:
	}

	delete(c.state.roles, r.Name)

	return &api.DeleteRoleOutput{}, nil
}

// ListRoles lists the roles under a path prefix, ordered by role ID as moto
// orders them. A listing leaves out each role's tags, permissions boundary and
// RoleLastUsed, as AWS does.
func (p *Provider) ListRoles(ctx context.Context, in *api.ListRolesInput) (*api.ListRolesOutput, error) {
	err := validate(
		text("PathPrefix", in.PathPrefix, &pathPrefixRule),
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

	matched := make([]*role, 0, len(c.state.roles))

	for _, r := range c.state.roles {
		if strings.HasPrefix(r.Path, prefix) {
			matched = append(matched, r)
		}
	}

	slices.SortFunc(matched, func(a, b *role) int { return cmp.Compare(a.ID, b.ID) })

	cut, next, err := page(matched, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}

	roles := make([]api.Role, len(cut))
	for i, r := range cut {
		roles[i] = *r.view(roleView{document: true, maxSession: true})
	}

	return &api.ListRolesOutput{Roles: roles, IsTruncated: new(next != nil), Marker: next}, nil
}

// deref32 is the value n points to, or 0.
func deref32(n *int32) int32 {
	if n == nil {
		return 0
	}

	return *n
}
