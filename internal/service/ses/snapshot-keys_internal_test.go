package ses

import (
	"encoding/json/v2"
	"os"
	"reflect"
	"strings"
	"testing"

	api "github.com/kylecannon/gostack/internal/api/ses"
	"github.com/kylecannon/gostack/internal/persist/persisttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// snapshotV1 is the frozen version 1 fixture; snapshotV1Extras is the same
// version with the members added since, which the frozen file never holds.
const (
	snapshotV1       = "testdata/snapshot-v1.json"
	snapshotV1Extras = "testdata/snapshot-v1-extras.json"
)

// Test_snapshotV1_holdsEveryKey fails when testdata/snapshot-v1-extras.json
// holds no member for a field of the snapshot types. That file is the frozen
// snapshot-v1.json plus the optional members added since, so every field is
// covered and a renamed one fails a restore test.
func Test_snapshotV1_holdsEveryKey(t *testing.T) {
	persisttest.RequireEveryKey[snapshotFile](t, snapshotV1Extras)
}

// Test_snapshotV1_holdsEveryAPIKey does the same for the receipt rules and
// event destinations, which the snapshot keeps in the generated API shapes.
// RequireEveryKey stops at a type of another package, so each list is walked
// from its own API type: a member of a rule, an action or a destination that
// the fixture never holds, or one renamed, fails here.
func Test_snapshotV1_holdsEveryAPIKey(t *testing.T) {
	data, err := os.ReadFile(snapshotV1Extras)
	require.NoError(t, err)

	var doc map[string]any

	require.NoError(t, json.Unmarshal(data, &doc))

	var rules, destinations []any

	filters := make([]any, 0, 1)

	for _, s := range members(doc["data"], "states") {
		for _, cs := range members(s, "configSets") {
			destinations = append(destinations, members(cs, "destinations")...)
		}

		filters = append(filters, members(s, "filters")...)

		for _, rs := range members(s, "ruleSets") {
			rules = append(rules, members(rs, "rules")...)
		}
	}

	require.NotEmpty(t, rules, "%s holds no receipt rule", snapshotV1Extras)
	require.NotEmpty(t, destinations, "%s holds no event destination", snapshotV1Extras)
	require.NotEmpty(t, filters, "%s holds no receipt filter", snapshotV1Extras)

	for _, list := range []struct {
		root  reflect.Type
		items []any
	}{
		{reflect.TypeFor[[]api.ReceiptRule](), rules},
		{reflect.TypeFor[[]api.EventDestination](), destinations},
		{reflect.TypeFor[[]api.ReceiptFilter](), filters},
	} {
		raw, err := json.Marshal(list.items)
		require.NoError(t, err)

		missing, err := persisttest.MissingKeys(list.root, raw)
		require.NoError(t, err)
		assert.Empty(t, missing, "%s holds no member for each of these; populate them in the fixture:\n  %s",
			snapshotV1Extras, strings.Join(missing, "\n  "))
	}
}

// members returns the member name of the JSON object v: its elements when it
// is a list, itself alone when it is an object, and nothing when it is absent.
func members(v any, name string) []any {
	obj, _ := v.(map[string]any)

	switch m := obj[name].(type) {
	case []any:
		return m
	case map[string]any:
		return []any{m}
	default:
		return nil
	}
}
