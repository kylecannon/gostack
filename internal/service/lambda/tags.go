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

	// Lambda holds no event source mapping or capacity provider, so a
	// well-formed ARN of one names one that does not exist.
	switch {
	case kind == "function":
		return target{name: name, qualifier: qualifier, account: parts[4], region: parts[3]}, nil
	case kind == "event-source-mapping" && mappingID.MatchString(name):
		return target{}, notFound("Event source mapping not found: " + resource)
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

// TagResource adds tags to a function, and gives its $LATEST a new revision.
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

	fn, err := functionAt(s, t)
	if err != nil {
		return nil, err
	}

	merged := maps.Clone(fn.Tags)
	maps.Copy(merged, in.Tags)

	if len(merged) > tagLimit {
		return nil, invalidParameter("Number of tags exceeds resource tag limit.")
	}

	fn.Tags = merged
	fn.latest().RevisionID = newRevision()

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

	fn, err := functionAt(s, t)
	if err != nil {
		return nil, err
	}

	for _, k := range in.TagKeys {
		delete(fn.Tags, k)
	}

	fn.latest().RevisionID = newRevision()

	return &lambdaapi.UntagResourceOutput{}, nil
}

// ListTags answers a function's tags.
func (p *Provider) ListTags(_ context.Context, in *lambdaapi.ListTagsInput) (*lambdaapi.ListTagsOutput, error) {
	s, t, err := p.taggedState(str(in.Resource))
	if err != nil {
		return nil, err
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	fn, err := functionAt(s, t)
	if err != nil {
		return nil, err
	}

	return &lambdaapi.ListTagsOutput{Tags: maps.Clone(fn.Tags)}, nil
}
