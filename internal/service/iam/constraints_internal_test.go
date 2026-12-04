package iam

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_constraintsMatchTheModel checks each rule against its shape in the
// vendored botocore model, so a re-vendored model that moves a bound fails
// here.
func Test_constraintsMatchTheModel(t *testing.T) {
	raw, err := os.ReadFile("../../../specs/botocore/iam/2010-05-08/service-2.json")
	require.NoError(t, err)

	var model struct {
		Shapes map[string]struct {
			Pattern string `json:"pattern"`
			Min     *int   `json:"min"`
			Max     *int   `json:"max"`
		} `json:"shapes"`
	}
	require.NoError(t, json.Unmarshal(raw, &model))

	bound := func(n *int) int {
		if n == nil {
			return 0
		}

		return *n
	}

	for _, r := range []*stringRule{
		&roleNameRule, &userNameRule, &existingUserNameRule, &policyNameRule, &pathRule, &policyPathRule,
		&pathPrefixRule, &accessKeyIDRule, &roleDescriptionRule, &policyDescriptionRule,
	} {
		shape, found := model.Shapes[r.shape]
		require.True(t, found, r.shape)
		assert.Equal(t, shape.Pattern, r.pattern, r.shape)
		assert.Equal(t, bound(shape.Min), r.min, r.shape)
		assert.Equal(t, bound(shape.Max), r.max, r.shape)

		if r.compiled != nil {
			require.NoError(t, r.compiled.Err(), r.shape)
		}
	}

	for _, r := range []*intRule{&maxItemsRule, &maxSessionDurationRule} {
		shape, found := model.Shapes[r.shape]
		require.True(t, found, r.shape)
		assert.Equal(t, bound(shape.Min), int(r.min), r.shape)
		assert.Equal(t, bound(shape.Max), int(r.max), r.shape)
	}
}
