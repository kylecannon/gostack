package lambda

import (
	"context"
	"maps"
	"strings"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// arnParts is how many colon-separated parts a function ARN has, a qualifier
// joined to the last.
const arnParts = 6

// taggable is the function a Resource ARN names, read as LocalStack's
// _get_account_id_and_region_for_taggable_resource reads it: the ARN's own
// account and region, and no qualifier.
func taggable(resource string) (target, error) {
	invalid := validation("1 validation error detected: Value '" + resource + "' at 'resource' failed to satisfy " +
		"constraint: Member must satisfy regular expression pattern: " + taggableARNPattern)

	parts := strings.SplitN(resource, ":", arnParts)
	if len(parts) != arnParts || parts[0] != "arn" || parts[3] == "" || parts[4] == "" || parts[5] == "" {
		return target{}, invalid
	}

	kind, rest, _ := strings.Cut(parts[5], ":")
	name, qualifier, qualified := strings.Cut(rest, ":")

	if qualified {
		if kind == "function" {
			return target{}, invalidParameter(
				"Tags on function aliases and versions are not supported. Please specify a function ARN.")
		}

		return target{}, invalid
	}

	// Lambda holds no capacity provider, so a well-formed ARN of one names one
	// that does not exist.
	switch {
	case kind == "function":
		return target{name: name, qualifier: qualifier, account: parts[4], region: parts[3]}, nil
	case kind == "event-source-mapping" && mappingID.MatchString(name):
		return target{name: name, account: parts[4], region: parts[3], mapping: true}, nil
	case kind == "capacity-provider" && aliasChars.MatchString(name):
		return target{}, notFound("Capacity provider not found: " + resource)
	default:
		return target{}, invalid
	}
}

// taggedState is the State and function a Resource ARN names.
func (p *Provider) taggedState(resource string) (*State, target, error) {
	t, err := taggable(resource)
	if err != nil {
		return nil, t, err
	}

	return p.stateAt(t.account, t.region), t, nil
}

// tagged is the tags of the function or mapping t names, and what a change
// of them also changes: a function's $LATEST takes a new revision. The
// caller holds s's lock.
func tagged(s *State, t target) (*map[string]string, func(), error) {
	if t.mapping {
		m := s.mappings[t.name]
		if m == nil {
			return nil, nil, notFound("Event source mapping not found: " + mappingARN(t.name, t.account, t.region))
		}

		return &m.Tags, func() {}, nil
	}

	fn, err := functionAt(s, t)
	if err != nil {
		return nil, nil, err
	}

	return &fn.Tags, func() { fn.latest().RevisionID = newRevision() }, nil
}

// TagResource adds tags to a function or an event source mapping. A
// function's $LATEST takes a new revision.
func (p *Provider) TagResource(
	_ context.Context, in *lambdaapi.TagResourceInput,
) (*lambdaapi.TagResourceOutput, error) {
	if len(in.Tags) == 0 {
		return nil, invalidParameter("An error occurred and the request cannot be processed.")
	}

	s, t, err := p.taggedState(str(in.Resource))
	if err != nil {
		return nil, err
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	tags, touch, err := tagged(s, t)
	if err != nil {
		return nil, err
	}

	merged := make(map[string]string, len(*tags)+len(in.Tags))
	maps.Copy(merged, *tags)
	maps.Copy(merged, in.Tags)

	if len(merged) > tagLimit {
		return nil, invalidParameter("Number of tags exceeds resource tag limit.")
	}

	*tags = merged

	touch()

	return &lambdaapi.TagResourceOutput{}, nil
}

// UntagResource removes tags from a function, and gives its $LATEST a new
// revision.
func (p *Provider) UntagResource(
	_ context.Context, in *lambdaapi.UntagResourceInput,
) (*lambdaapi.UntagResourceOutput, error) {
	if len(in.TagKeys) == 0 {
		return nil, validation("1 validation error detected: Value null at 'tagKeys' failed to satisfy constraint: " +
			"Member must not be null")
	}

	s, t, err := p.taggedState(str(in.Resource))
	if err != nil {
		return nil, err
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	tags, touch, err := tagged(s, t)
	if err != nil {
		return nil, err
	}

	for _, k := range in.TagKeys {
		delete(*tags, k)
	}

	touch()

	return &lambdaapi.UntagResourceOutput{}, nil
}

// ListTags answers the tags of a function or an event source mapping.
func (p *Provider) ListTags(_ context.Context, in *lambdaapi.ListTagsInput) (*lambdaapi.ListTagsOutput, error) {
	s, t, err := p.taggedState(str(in.Resource))
	if err != nil {
		return nil, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	tags, _, err := tagged(s, t)
	if err != nil {
		return nil, err
	}

	out := make(map[string]string, len(*tags))
	maps.Copy(out, *tags)

	return &lambdaapi.ListTagsOutput{Tags: out}, nil
}
