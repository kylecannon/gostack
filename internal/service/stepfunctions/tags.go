package stepfunctions

import (
	"context"
	"slices"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
)

// taggedMachine returns the machine arn names for a tag operation. Only a
// state machine is tagged: a version, an alias or anything else is not found.
// The caller holds the State's lock.
func (s *State) taggedMachine(arn string) (*machine, error) {
	m := s.machines[arn]
	if m == nil {
		return nil, sfnapi.NewResourceNotFound("Resource not found: '" + arn + "'")
	}

	return m, nil
}

// errEmptyTagKey is the error for a tag key that is empty.
var errEmptyTagKey = sfnapi.NewValidationException("")

// TagResource sets tags on a state machine. A key already set keeps its place
// and takes the new value.
func (p *Provider) TagResource(ctx context.Context, in *sfnapi.TagResourceInput) (*sfnapi.TagResourceOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()

	m, err := s.taggedMachine(deref(in.ResourceArn))
	if err != nil {
		return nil, err
	}

	for _, t := range in.Tags {
		if deref(t.Key) == "" {
			return nil, errEmptyTagKey
		}
	}

	for _, t := range in.Tags {
		m.setTag(*t.Key, deref(t.Value))
	}

	return &sfnapi.TagResourceOutput{}, nil
}

// UntagResource removes tags from a state machine. A key that is not set is
// removed already.
func (p *Provider) UntagResource(
	ctx context.Context, in *sfnapi.UntagResourceInput,
) (*sfnapi.UntagResourceOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()

	m, err := s.taggedMachine(deref(in.ResourceArn))
	if err != nil {
		return nil, err
	}

	if slices.Contains(in.TagKeys, "") {
		return nil, errEmptyTagKey
	}

	m.Tags = slices.DeleteFunc(m.Tags, func(t tag) bool { return slices.Contains(in.TagKeys, t.Key) })

	return &sfnapi.UntagResourceOutput{}, nil
}

// ListTagsForResource answers with a state machine's tags in the order they
// were first set.
func (p *Provider) ListTagsForResource(
	ctx context.Context, in *sfnapi.ListTagsForResourceInput,
) (*sfnapi.ListTagsForResourceOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()

	m, err := s.taggedMachine(deref(in.ResourceArn))
	if err != nil {
		return nil, err
	}

	out := &sfnapi.ListTagsForResourceOutput{Tags: make([]sfnapi.Tag, 0, len(m.Tags))}
	for _, t := range m.Tags {
		out.Tags = append(out.Tags, sfnapi.Tag{Key: new(t.Key), Value: new(t.Value)})
	}

	return out, nil
}
