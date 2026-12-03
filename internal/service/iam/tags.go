package iam

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	api "github.com/kylecannon/gostack/internal/api/iam"
)

const (
	// maxTags is how many tags a request may carry, and how many a role or a
	// policy holds.
	maxTags        = 50
	maxTagKeyLen   = 128
	maxTagValueLen = 256

	tagsParam    = "tags"
	tagKeysParam = "tagKeys"
	tagKeyParam  = "tags.X.member.key"
)

// tagKeyPattern is the pattern a tag key matches: AWS's
// [\p{L}\p{Z}\p{N}_.:/=+\-@]+, which moto checks.
var tagKeyPattern = regexp.MustCompile(`^[\p{L}\p{Z}\p{N}_.:/=+\-@]+$`)

// tooManyTags is moto's TooManyTags.
func tooManyTags(count int, param string) error {
	return validationError(fmt.Sprintf("1 validation error detected: Value '%d tags' at '%s' failed to satisfy "+
		"constraint: Member must have length less than or equal to %d.", count, param, maxTags))
}

// tagLimit is the error for a tag request that would leave a role or a policy
// with more than 50 tags: LimitExceeded, the error the TagRole and TagPolicy
// references list for it. moto does not check the total.
func tagLimit() error {
	return api.NewLimitExceededException("The number of tags has reached the maximum limit.")
}

// checkTagKey is moto's _validate_tag_key: the length, then the pattern.
func checkTagKey(key, param string) error {
	if utf8.RuneCountInString(key) > maxTagKeyLen {
		return validationError(fmt.Sprintf("1 validation error detected: Value '%s' at '%s' failed to satisfy "+
			"constraint: Member must have length less than or equal to %d.", key, param, maxTagKeyLen))
	}

	if !tagKeyPattern.MatchString(key) {
		return validationError(fmt.Sprintf("1 validation error detected: Value '%s' at '%s' failed to satisfy "+
			`constraint: Member must satisfy regular expression pattern: [\p{L}\p{Z}\p{N}_.:/=+\-@]+`, key, param))
	}

	return nil
}

// checkTags is moto's _tag_verification: at most 50 tags, no key twice in
// any case, each key and value within its limits. It returns the tags in the
// order given.
func checkTags(given []api.Tag) ([]tag, error) {
	if len(given) > maxTags {
		return nil, tooManyTags(len(given), tagsParam)
	}

	tags := make([]tag, 0, len(given))
	seen := make(map[string]bool, len(given))

	for _, t := range given {
		key, value := deref(t.Key), deref(t.Value)

		folded := strings.ToLower(key)
		if seen[folded] {
			return nil, api.NewInvalidInputException(
				"Duplicate tag keys found. Please note that Tag keys are case insensitive.")
		}

		seen[folded] = true

		err := checkTagKey(key, tagKeyParam)
		if err != nil {
			return nil, err
		}

		if utf8.RuneCountInString(value) > maxTagValueLen {
			return nil, validationError(fmt.Sprintf("1 validation error detected: Value '%s' at "+
				"'tags.X.member.value' failed to satisfy constraint: Member must have length less than or equal to %d.",
				value, maxTagValueLen))
		}

		tags = append(tags, tag{Key: key, Value: value})
	}

	return tags, nil
}

// checkTagKeys checks the keys of an untag request.
func checkTagKeys(keys []string) error {
	if len(keys) > maxTags {
		return tooManyTags(len(keys), tagKeysParam)
	}

	for _, key := range keys {
		err := checkTagKey(key, tagKeysParam)
		if err != nil {
			return err
		}
	}

	return nil
}

// tagKey is the form of a tag key two keys are compared in: exactKey for a
// role's, as moto compares them, and strings.ToLower for a policy's, which
// match in any case.
type tagKey func(string) string

// exactKey compares role tag keys as they are.
func exactKey(key string) string { return key }

// merge puts the tags of add on top of have, replacing those whose key
// matches under key.
func merge(have, add []tag, key tagKey) []tag {
	kept := slices.DeleteFunc(slices.Clone(have), func(t tag) bool {
		return slices.ContainsFunc(add, func(a tag) bool { return key(a.Key) == key(t.Key) })
	})

	return append(kept, add...)
}

// apiTags is tags in the API's shape, nil when there are none.
func apiTags(tags []tag) []api.Tag {
	if len(tags) == 0 {
		return nil
	}

	out := make([]api.Tag, len(tags))
	for i, t := range tags {
		out[i] = api.Tag{Key: new(t.Key), Value: new(t.Value)}
	}

	return out
}

// listTags is a page of tags sorted by key, compared under key, as moto sorts
// a policy's tags by their lower-case key and a role's by the key. It never
// returns nil tags: an empty list is an empty element on the wire.
func listTags(tags []tag, key tagKey, marker *string, maxItems *int32) ([]api.Tag, *string, error) {
	sorted := slices.SortedStableFunc(slices.Values(tags), func(a, b tag) int {
		return cmp.Compare(key(a.Key), key(b.Key))
	})

	cut, next, err := page(sorted, marker, maxItems)
	if err != nil {
		return nil, nil, err
	}

	out := apiTags(cut)
	if out == nil {
		out = []api.Tag{}
	}

	return out, next, nil
}

// TagRole adds tags to a role, replacing any with the same key.
func (p *Provider) TagRole(ctx context.Context, in *api.TagRoleInput) (*api.TagRoleOutput, error) {
	err := validate(text("RoleName", in.RoleName, &roleNameRule))
	if err != nil {
		return nil, err
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	tags, err := checkTags(in.Tags)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	r, err := c.state.role(deref(in.RoleName))
	if err != nil {
		return nil, err
	}

	merged := merge(r.Tags, tags, exactKey)
	if len(merged) > maxTags {
		return nil, tagLimit()
	}

	r.Tags = merged

	return &api.TagRoleOutput{}, nil
}

// UntagRole removes the tags with the given keys from a role.
func (p *Provider) UntagRole(ctx context.Context, in *api.UntagRoleInput) (*api.UntagRoleOutput, error) {
	err := validate(text("RoleName", in.RoleName, &roleNameRule))
	if err != nil {
		return nil, err
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkTagKeys(in.TagKeys)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	r, err := c.state.role(deref(in.RoleName))
	if err != nil {
		return nil, err
	}

	r.Tags = slices.DeleteFunc(r.Tags, func(t tag) bool { return slices.Contains(in.TagKeys, t.Key) })

	return &api.UntagRoleOutput{}, nil
}

// ListRoleTags lists a role's tags by key.
func (p *Provider) ListRoleTags(ctx context.Context, in *api.ListRoleTagsInput) (*api.ListRoleTagsOutput, error) {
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

	tags, next, err := listTags(r.Tags, exactKey, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}

	return &api.ListRoleTagsOutput{Tags: tags, IsTruncated: new(next != nil), Marker: next}, nil
}

// TagPolicy adds tags to a managed policy, replacing any whose key matches in
// any case.
func (p *Provider) TagPolicy(ctx context.Context, in *api.TagPolicyInput) (*api.TagPolicyOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	tags, err := checkTags(in.Tags)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	pol, err := c.state.policy(deref(in.PolicyArn))
	if err != nil {
		return nil, err
	}

	merged := merge(pol.Tags, tags, strings.ToLower)
	if len(merged) > maxTags {
		return nil, tagLimit()
	}

	pol.Tags = merged

	return &api.TagPolicyOutput{}, nil
}

// UntagPolicy removes the tags whose keys match the given ones in any case.
func (p *Provider) UntagPolicy(ctx context.Context, in *api.UntagPolicyInput) (*api.UntagPolicyOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkTagKeys(in.TagKeys)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	pol, err := c.state.policy(deref(in.PolicyArn))
	if err != nil {
		return nil, err
	}

	pol.Tags = slices.DeleteFunc(pol.Tags, func(t tag) bool {
		return slices.ContainsFunc(in.TagKeys, func(key string) bool { return strings.EqualFold(key, t.Key) })
	})

	return &api.UntagPolicyOutput{}, nil
}

// ListPolicyTags lists a managed policy's tags by key, in any case.
func (p *Provider) ListPolicyTags(
	ctx context.Context, in *api.ListPolicyTagsInput,
) (*api.ListPolicyTagsOutput, error) {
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

	tags, next, err := listTags(pol.Tags, strings.ToLower, in.Marker, in.MaxItems)
	if err != nil {
		return nil, err
	}

	return &api.ListPolicyTagsOutput{Tags: tags, IsTruncated: new(next != nil), Marker: next}, nil
}
