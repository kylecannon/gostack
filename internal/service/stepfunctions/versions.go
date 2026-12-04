package stepfunctions

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/protocol"
)

// publish returns the version published from m's current revision, publishing
// it first when there is none. The caller holds the State's lock.
func (s *State) publish(m *machine, description string, now time.Time) *version {
	if arn, ok := m.Published[m.RevisionID]; ok {
		if v := s.versions[arn]; v != nil {
			return v
		}
	}

	m.LastVersion++
	v := &version{
		Number: m.LastVersion, ARN: m.ARN + ":" + strconv.Itoa(m.LastVersion), MachineARN: m.ARN, Name: m.Name,
		Description: description, Created: now, body: m.body,
	}

	if m.Published == nil {
		m.Published = map[string]string{}
	}

	m.Published[m.RevisionID] = v.ARN
	s.versions[v.ARN] = v

	return v
}

// initialRevision is the revision id a request gives for a machine no update
// has changed yet, which has no revision id of its own.
const initialRevision = "INITIAL"

// PublishStateMachineVersion publishes a state machine's current revision, or
// answers with the version already published from it. A revision id that is
// not the current one is a conflict.
func (p *Provider) PublishStateMachineVersion(
	ctx context.Context, in *sfnapi.PublishStateMachineVersionInput,
) (*sfnapi.PublishStateMachineVersionOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.StateMachineArn)

	err = checkMachineARN(arn)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()

	m := s.machines[arn]
	if m == nil {
		return nil, machineMissing(arn)
	}

	if current := cmp.Or(m.RevisionID, initialRevision); in.RevisionId != nil && *in.RevisionId != current {
		return nil, sfnapi.NewConflictException("Failed to publish the State Machine version for revision " +
			*in.RevisionId + ". The current State Machine revision is " + current + ".")
	}

	v := s.publish(m, deref(in.Description), p.now().UTC())

	return &sfnapi.PublishStateMachineVersionOutput{
		CreationDate: &protocol.Time{Time: v.Created}, StateMachineVersionArn: new(v.ARN),
	}, nil
}

// ListStateMachineVersions answers with a state machine's versions, newest
// first, a page at a time.
func (p *Provider) ListStateMachineVersions(
	ctx context.Context, in *sfnapi.ListStateMachineVersionsInput,
) (*sfnapi.ListStateMachineVersionsOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.StateMachineArn)

	err = checkMachineARN(arn)
	if err != nil {
		return nil, err
	}

	err = checkPaging(in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()

	m := s.machines[arn]
	if m == nil {
		return nil, sfnapi.NewInvalidArn("Invalid arn: " + arn)
	}

	versions := make([]*version, 0, len(m.Published))
	for _, versionARN := range m.Published {
		if v := s.versions[versionARN]; v != nil {
			versions = append(versions, v)
		}
	}

	slices.SortFunc(versions, func(a, b *version) int {
		return cmp.Or(b.Created.Compare(a.Created), cmp.Compare(b.Number, a.Number))
	})

	items := make([]sfnapi.StateMachineVersionListItem, 0, len(versions))
	for _, v := range versions {
		items = append(items, sfnapi.StateMachineVersionListItem{
			StateMachineVersionArn: new(v.ARN), CreationDate: &protocol.Time{Time: v.Created},
		})
	}

	items, next := page(items, func(i sfnapi.StateMachineVersionListItem) string { return *i.StateMachineVersionArn },
		in.NextToken, pageSize(in.MaxResults))

	return &sfnapi.ListStateMachineVersionsOutput{StateMachineVersions: items, NextToken: next}, nil
}

// DeleteStateMachineVersion deletes a version no alias routes to. A version
// that does not exist is deleted already.
func (p *Provider) DeleteStateMachineVersion(
	ctx context.Context, in *sfnapi.DeleteStateMachineVersionInput,
) (*sfnapi.DeleteStateMachineVersionOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.StateMachineVersionArn)

	err = checkMachineARN(arn)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()

	v := s.versions[arn]
	if v == nil {
		return &sfnapi.DeleteStateMachineVersionOutput{}, nil
	}

	var routers []*alias

	for _, a := range s.aliases {
		if slices.ContainsFunc(a.Routing, func(r route) bool { return r.VersionARN == arn }) {
			routers = append(routers, a)
		}
	}

	if len(routers) > 0 {
		slices.SortFunc(routers, func(a, b *alias) int { return a.Created.Compare(b.Created) })

		names := make([]string, len(routers))
		for i, a := range routers {
			names[i] = a.Name
		}

		return nil, sfnapi.NewConflictException("Version to be deleted must not be referenced by an alias. " +
			"Current list of aliases referencing this version: [" + strings.Join(names, ", ") + "]")
	}

	if m := s.machines[v.MachineARN]; m != nil {
		maps.DeleteFunc(m.Published, func(_, versionARN string) bool { return versionARN == arn })
	}

	delete(s.versions, arn)

	return &sfnapi.DeleteStateMachineVersionOutput{}, nil
}
