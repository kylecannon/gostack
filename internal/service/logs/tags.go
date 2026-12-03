package logs

import (
	"context"
	"iter"
	"maps"
	"slices"

	logsapi "github.com/kylecannon/gostack/internal/api/logs"
)

// tagGroup runs edit on the tags of the named group, under the State's lock
// held for writing.
func (s *State) tagGroup(name string, edit func(tags map[string]string)) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	g, err := s.lookupGroup(name)
	if err != nil {
		return err
	}

	if g.tags == nil {
		g.tags = map[string]string{}
	}

	edit(g.tags)

	return nil
}

// checkTagKeys refuses an empty tag key: botocore bounds a key to 1..128
// characters.
func checkTagKeys(member string, keys iter.Seq[string]) error {
	for key := range keys {
		if key == "" {
			return tooShort(member)
		}
	}

	return nil
}

// groupTags returns a copy of the named group's tags, never nil, so an
// untagged group answers {}.
func (s *State) groupTags(name string) (map[string]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	g, err := s.lookupGroup(name)
	if err != nil {
		return nil, err
	}

	tags := make(map[string]string, len(g.tags))
	maps.Copy(tags, g.tags)

	return tags, nil
}

// arnState returns the State and group name of a log group ARN. An ARN of
// anything else is a resource that does not exist.
func (p *Provider) arnState(arn *string) (*State, string, error) {
	if arn == nil {
		return nil, "", missing("resourceArn")
	}

	ref, ok := groupFromARN(*arn)
	if !ok {
		return nil, "", errGroupMissing
	}

	return p.stateAt(ref.accountID, ref.region), ref.name, nil
}

// TagLogGroup adds tags to a group by its name.
func (p *Provider) TagLogGroup(
	ctx context.Context, in *logsapi.TagLogGroupInput,
) (*logsapi.TagLogGroupOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = in.Validate()
	if err != nil {
		return nil, err
	}

	err = checkTagKeys("tags", maps.Keys(in.Tags))
	if err != nil {
		return nil, err
	}

	if in.LogGroupName == nil {
		return nil, missing("logGroupName")
	}

	err = c.state.tagGroup(*in.LogGroupName, func(tags map[string]string) { maps.Copy(tags, in.Tags) })
	if err != nil {
		return nil, err
	}

	return &logsapi.TagLogGroupOutput{}, nil
}

// UntagLogGroup removes tags from a group by its name.
func (p *Provider) UntagLogGroup(
	ctx context.Context, in *logsapi.UntagLogGroupInput,
) (*logsapi.UntagLogGroupOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = in.Validate()
	if err != nil {
		return nil, err
	}

	err = checkTagKeys("tags", slices.Values(in.Tags))
	if err != nil {
		return nil, err
	}

	if in.LogGroupName == nil {
		return nil, missing("logGroupName")
	}

	err = c.state.tagGroup(*in.LogGroupName, func(tags map[string]string) {
		for _, key := range in.Tags {
			delete(tags, key)
		}
	})
	if err != nil {
		return nil, err
	}

	return &logsapi.UntagLogGroupOutput{}, nil
}

// ListTagsLogGroup returns a group's tags by its name.
func (p *Provider) ListTagsLogGroup(
	ctx context.Context, in *logsapi.ListTagsLogGroupInput,
) (*logsapi.ListTagsLogGroupOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = in.Validate()
	if err != nil {
		return nil, err
	}

	if in.LogGroupName == nil {
		return nil, missing("logGroupName")
	}

	tags, err := c.state.groupTags(*in.LogGroupName)
	if err != nil {
		return nil, err
	}

	return &logsapi.ListTagsLogGroupOutput{Tags: tags}, nil
}

// TagResource adds tags to a group by its ARN.
func (p *Provider) TagResource(
	_ context.Context, in *logsapi.TagResourceInput,
) (*logsapi.TagResourceOutput, error) {
	err := in.Validate()
	if err != nil {
		return nil, err
	}

	err = checkTagKeys("tags", maps.Keys(in.Tags))
	if err != nil {
		return nil, err
	}

	state, name, err := p.arnState(in.ResourceArn)
	if err != nil {
		return nil, err
	}

	err = state.tagGroup(name, func(tags map[string]string) { maps.Copy(tags, in.Tags) })
	if err != nil {
		return nil, err
	}

	return &logsapi.TagResourceOutput{}, nil
}

// UntagResource removes tags from a group by its ARN.
func (p *Provider) UntagResource(
	_ context.Context, in *logsapi.UntagResourceInput,
) (*logsapi.UntagResourceOutput, error) {
	err := in.Validate()
	if err != nil {
		return nil, err
	}

	err = checkTagKeys("tagKeys", slices.Values(in.TagKeys))
	if err != nil {
		return nil, err
	}

	state, name, err := p.arnState(in.ResourceArn)
	if err != nil {
		return nil, err
	}

	err = state.tagGroup(name, func(tags map[string]string) {
		for _, key := range in.TagKeys {
			delete(tags, key)
		}
	})
	if err != nil {
		return nil, err
	}

	return &logsapi.UntagResourceOutput{}, nil
}

// ListTagsForResource returns a group's tags by its ARN.
func (p *Provider) ListTagsForResource(
	_ context.Context, in *logsapi.ListTagsForResourceInput,
) (*logsapi.ListTagsForResourceOutput, error) {
	err := in.Validate()
	if err != nil {
		return nil, err
	}

	state, name, err := p.arnState(in.ResourceArn)
	if err != nil {
		return nil, err
	}

	tags, err := state.groupTags(name)
	if err != nil {
		return nil, err
	}

	return &logsapi.ListTagsForResourceOutput{Tags: tags}, nil
}
