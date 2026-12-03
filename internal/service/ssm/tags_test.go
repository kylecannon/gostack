package ssm_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/service/ssm"
	"github.com/stretchr/testify/require"
)

const (
	tagParam     = "/tags/p"
	fieldTagKeys = "TagKeys"

	// The rules of the Tag shape, as the constraint message spells them.
	mustNotBeNull = " failed to satisfy constraint: Member must not be null"
	atLeastOne    = " failed to satisfy constraint: Member must have length greater than or equal to 1"

	nullTagKey     = "1 validation error detected: Value null at 'tags.1.member.key'" + mustNotBeNull
	nullTagValue   = "1 validation error detected: Value null at 'tags.1.member.value'" + mustNotBeNull
	emptyTagKey    = "1 validation error detected: Value '' at 'tags.1.member.key'" + atLeastOne
	emptyTagKeyTwo = "1 validation error detected: Value '' at 'tags.2.member.key'" + atLeastOne
	bothTagMembers = "2 validation errors detected: Value null at 'tags.1.member.key'" + mustNotBeNull +
		"; Value null at 'tags.1.member.value'" + mustNotBeNull
	emptyRemovedKey = "1 validation error detected: Value '' at 'tagKeys.2.member'" + atLeastOne
)

// Test_aTagNeedsAKeyAndAValue: the Tag shape of the API model requires Key and
// Value, and bounds Key at one character or more. A tag with no key was stored
// under the empty key and listed back as {"Key":"","Value":"v"}, a tag AWS
// cannot hold. PutParameter and AddTagsToResource answer 400 and change
// nothing, and so does RemoveTagsFromResource for a key shorter than one.
func Test_aTagNeedsAKeyAndAValue(t *testing.T) {
	c := newClient(t, ssm.New())
	url := c.url

	c.ok(kPutParameter, obj{kName: tagParam, kValue: "1", kType: kString})

	good := obj{fieldKey: "a", kValue: "1"}

	for _, tt := range []struct {
		name string
		tags []obj
		want string
	}{
		{"no key", []obj{{kValue: "v"}}, nullTagKey},
		{"no value", []obj{{fieldKey: "k"}}, nullTagValue},
		{"an empty key", []obj{{fieldKey: "", kValue: "v"}}, emptyTagKey},
		{"neither member", []obj{{}}, bothTagMembers},
		{"the second tag", []obj{good, {fieldKey: "", kValue: "v"}}, emptyTagKeyTwo},
	} {
		t.Run("AddTagsToResource/"+tt.name, func(t *testing.T) {
			sub := &client{t: t, url: url}

			msg := sub.fails(kAddTagsToResource, obj{
				kResourceType: resourceParameter, kResourceID: tagParam, kTags: tt.tags,
			}, kValidationException)
			require.Equal(t, tt.want, msg)
		})

		t.Run("PutParameter/"+tt.name, func(t *testing.T) {
			sub := &client{t: t, url: url}

			msg := sub.fails(kPutParameter, obj{
				kName: "/tags/new", kValue: "1", kType: kString, kTags: tt.tags,
			}, kValidationException)
			require.Equal(t, tt.want, msg)
		})

		t.Run("CreateMaintenanceWindow/"+tt.name, func(t *testing.T) {
			sub := &client{t: t, url: url}

			msg := sub.fails(kCreateMaintenanceWindow, obj{
				kName: "w", kSchedule: "cron(0 0 * * ? *)", kDuration: 2, kCutoff: 1, kAllowUnassociated: false,
				kTags: tt.tags,
			}, kValidationException)
			require.Equal(t, tt.want, msg)
			require.Empty(t, list(sub.ok("DescribeMaintenanceWindows", obj{}), "WindowIdentities"))
		})
	}

	// None of the refused calls stored anything: not the tags of the one that
	// also had a good tag, and not the parameter a put would have made.
	listed := c.ok(kListTagsForResource, obj{kResourceType: resourceParameter, kResourceID: tagParam})
	require.Empty(t, list(listed, kTagList))
	c.fails(kGetParameter, obj{kName: "/tags/new"}, kParameterNotFound)

	msg := c.fails(kRemoveTagsFromResource, obj{
		kResourceType: resourceParameter, kResourceID: tagParam, fieldTagKeys: []string{"a", ""},
	}, kValidationException)
	require.Equal(t, emptyRemovedKey, msg)

	// A value may be empty: the model's minimum for it is 0.
	c.ok(kAddTagsToResource, obj{
		kResourceType: resourceParameter, kResourceID: tagParam, kTags: []obj{{fieldKey: "k", kValue: ""}},
	})
	require.Equal(t, []any{map[string]any{fieldKey: "k", kValue: ""}},
		list(c.ok(kListTagsForResource, obj{kResourceType: resourceParameter, kResourceID: tagParam}), kTagList))
}

// Test_tagsKeepTheOrderTheyWereAdded: ListTagsForResource lists a resource's
// tags in the order their keys were first added, as LocalStack does; a key
// added again keeps its place and takes the new value, and one removed and
// added again goes last. They were listed sorted by key. The order is written
// to a snapshot and read back from it.
func Test_tagsKeepTheOrderTheyWereAdded(t *testing.T) {
	p := ssm.New()
	c := newClient(t, p)

	tag := func(k, v string) obj { return obj{fieldKey: k, kValue: v} }
	listed := func(c *client, resourceType string, id any) []any {
		return list(c.ok(kListTagsForResource, obj{kResourceType: resourceType, kResourceID: id}), kTagList)
	}
	want := []any{tag("a", "2"), tag("c", "1"), tag("b", "3")}

	c.ok(kPutParameter, obj{kName: tagParam, kValue: "1", kType: kString, kTags: []obj{tag("b", "1"), tag("a", "1")}})
	c.ok(kAddTagsToResource, obj{
		kResourceType: resourceParameter, kResourceID: tagParam, kTags: []obj{tag("c", "1"), tag("a", "2")},
	})
	c.ok(kRemoveTagsFromResource, obj{
		kResourceType: resourceParameter, kResourceID: tagParam, fieldTagKeys: []string{"b"},
	})
	c.ok(kAddTagsToResource, obj{kResourceType: resourceParameter, kResourceID: tagParam, kTags: []obj{tag("b", "3")}})
	require.Equal(t, want, listed(c, resourceParameter, tagParam))

	w := dailyWindow("w")
	w[kTags] = []obj{tag("z", "1"), tag("y", "1")}
	id := c.ok(kCreateMaintenanceWindow, w)[fieldWindowID]
	require.Equal(t, []any{tag("z", "1"), tag("y", "1")}, listed(c, "MaintenanceWindow", id))

	var file bytes.Buffer
	require.NoError(t, p.Snapshot(&file))
	require.Contains(t, file.String(), `"tags":{"a":"2","c":"1","b":"3"}`)

	q := ssm.New()
	require.NoError(t, q.Restore(bytes.NewReader(file.Bytes())))

	r := newClient(t, q)
	require.Equal(t, want, listed(r, resourceParameter, tagParam))
	require.Equal(t, []any{tag("z", "1"), tag("y", "1")}, listed(r, "MaintenanceWindow", id))

	// Tags that are not an object of strings are no snapshot.
	bad := strings.Replace(file.String(), `"tags":{"a":"2","c":"1","b":"3"}`, `"tags":["a"]`, 1)
	require.Error(t, ssm.New().Restore(strings.NewReader(bad)))
}
