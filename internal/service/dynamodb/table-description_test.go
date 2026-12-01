package dynamodb_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// describedIndexes lists the indexes of kind in a table description, one
// line each: name, status, backfilling, IndexSizeBytes, ItemCount and the
// throughput members sent, "-" for a member not sent.
func describedIndexes(tb testing.TB, desc map[string]any, kind string) []string {
	tb.Helper()

	list, _ := desc[kind].([]any)
	lines := make([]string, 0, len(list))

	for _, raw := range list {
		index, ok := raw.(map[string]any)
		require.True(tb, ok, "%s holds an object", kind)

		member := func(name string) string {
			if v, ok := index[name]; ok {
				return fmt.Sprint(v)
			}

			return "-"
		}

		throughput := "-"
		if pt, ok := index["ProvisionedThroughput"].(map[string]any); ok {
			throughput = fmt.Sprintf("r=%v w=%v dec=%v", pt["ReadCapacityUnits"], pt["WriteCapacityUnits"],
				pt["NumberOfDecreasesToday"])
		}

		lines = append(lines, strings.Join([]string{
			member("IndexName"), member("IndexStatus"), member("Backfilling"),
			member("IndexSizeBytes"), member("ItemCount"), throughput,
		}, " "))
	}

	return lines
}

// Test_tableDescription_indexViews: CreateTable, DescribeTable, UpdateTable
// and DeleteTable describe a table's indexes as the LocalStack image does
// for a table with three global and two local indexes whose names' HashMap
// order differs from their creation order: the order, each index's own
// IndexSizeBytes and ItemCount, a created index CREATING with no size, and
// DeleteTable's throughput without NumberOfDecreasesToday.
func Test_tableDescription_indexViews(t *testing.T) {
	s := newStack(t)

	gsi := func(name, attr string) string {
		return `{"IndexName":"` + name + `","KeySchema":[{"AttributeName":"` + attr + `","KeyType":"HASH"}],` +
			`"Projection":{"ProjectionType":"ALL"},"ProvisionedThroughput":{"ReadCapacityUnits":5,"WriteCapacityUnits":5}}`
	}
	lsi := func(name, attr string) string {
		return `{"IndexName":"` + name + `","KeySchema":[{"AttributeName":"pk","KeyType":"HASH"},` +
			`{"AttributeName":"` + attr + `","KeyType":"RANGE"}],"Projection":{"ProjectionType":"KEYS_ONLY"}}`
	}
	defs := func(names ...string) string {
		parts := make([]string, 0, len(names))
		for _, n := range names {
			parts = append(parts, `{"AttributeName":"`+n+`","AttributeType":"S"}`)
		}

		return `[` + strings.Join(parts, ",") + `]`
	}

	created := s.ok(t, "CreateTable", `{"TableName":"uti",`+
		`"KeySchema":[{"AttributeName":"pk","KeyType":"HASH"},{"AttributeName":"sk","KeyType":"RANGE"}],`+
		`"AttributeDefinitions":`+defs("pk", "sk", "a", "b", "c", "l1", "l2")+`,`+
		`"ProvisionedThroughput":{"ReadCapacityUnits":5,"WriteCapacityUnits":5},`+
		`"GlobalSecondaryIndexes":[`+gsi("zeta", "a")+`,`+gsi("alpha", "b")+`,`+gsi("mid-index", "c")+`],`+
		`"LocalSecondaryIndexes":[`+lsi("lsi-z", "l1")+`,`+lsi("lsi-a", "l2")+`]}`)

	desc, _ := created["TableDescription"].(map[string]any)
	require.Equal(t, []string{"lsi-z - - - - -", "lsi-a - - - - -"},
		describedIndexes(t, desc, "LocalSecondaryIndexes"), "CreateTable: request order, no size")
	require.Equal(t, []string{
		"zeta ACTIVE - 0 0 r=5 w=5 dec=0", "alpha ACTIVE - 0 0 r=5 w=5 dec=0", "mid-index ACTIVE - 0 0 r=5 w=5 dec=0",
	}, describedIndexes(t, desc, "GlobalSecondaryIndexes"), "CreateTable: request order")

	pad := strings.Repeat("y", 100)
	for n := range 3 {
		item := fmt.Sprintf(`"pk":{"S":"p"},"sk":{"S":"s%d"},"a":{"S":"%s"},"pad":{"S":"%s"}`,
			n, strings.Repeat("x", 10+n), pad)
		if n == 0 {
			item += `,"b":{"S":"bb"},"l2":{"S":"l"}`
		}

		if n < 2 {
			item += `,"c":{"S":"cc"},"l1":{"S":"l"}`
		}

		s.ok(t, "PutItem", `{"TableName":"uti","Item":{`+item+`}}`)
	}

	locals := []string{"lsi-a - - 133 1 -", "lsi-z - - 261 2 -"}
	globals := func(alphaThroughput string) []string {
		return []string{
			"zeta ACTIVE - 384 3 r=5 w=5 dec=0", "alpha ACTIVE - 133 1 " + alphaThroughput,
			"mid-index ACTIVE - 261 2 r=5 w=5 dec=0",
		}
	}

	described := s.ok(t, "DescribeTable", `{"TableName":"uti"}`)
	desc, _ = described["Table"].(map[string]any)
	require.Equal(t, locals, describedIndexes(t, desc, "LocalSecondaryIndexes"), "DescribeTable")
	require.Equal(t, globals("r=5 w=5 dec=0"), describedIndexes(t, desc, "GlobalSecondaryIndexes"), "DescribeTable")

	updated := s.ok(t, "UpdateTable", `{"TableName":"uti","GlobalSecondaryIndexUpdates":[{"Update":{"IndexName":"alpha",`+
		`"ProvisionedThroughput":{"ReadCapacityUnits":6,"WriteCapacityUnits":6}}}]}`)
	desc, _ = updated["TableDescription"].(map[string]any)
	require.Equal(t, locals, describedIndexes(t, desc, "LocalSecondaryIndexes"), "UpdateTable")
	require.Equal(t, globals("r=6 w=6 dec=0"), describedIndexes(t, desc, "GlobalSecondaryIndexes"), "UpdateTable")

	updated = s.ok(t, "UpdateTable", `{"TableName":"uti","AttributeDefinitions":`+
		defs("pk", "sk", "a", "b", "c", "d", "l1", "l2")+`,"GlobalSecondaryIndexUpdates":[{"Create":`+gsi("beta", "d")+`}]}`)
	desc, _ = updated["TableDescription"].(map[string]any)
	require.Equal(t, locals, describedIndexes(t, desc, "LocalSecondaryIndexes"), "UpdateTable creating an index")
	require.Equal(t, append(globals("r=6 w=6 dec=0"), "beta CREATING false - - r=5 w=5 dec=0"),
		describedIndexes(t, desc, "GlobalSecondaryIndexes"), "UpdateTable creating an index")

	deleted := s.ok(t, "DeleteTable", `{"TableName":"uti"}`)
	desc, _ = deleted["TableDescription"].(map[string]any)
	require.Equal(t, locals, describedIndexes(t, desc, "LocalSecondaryIndexes"), "DeleteTable")
	// beta is ACTIVE from the call after UpdateTable on in gostack, where
	// the image keeps it CREATING (docs/compat.md).
	require.Equal(t, []string{
		"zeta ACTIVE - 384 3 r=5 w=5 dec=<nil>", "alpha ACTIVE - 133 1 r=6 w=6 dec=<nil>",
		"mid-index ACTIVE - 261 2 r=5 w=5 dec=<nil>", "beta ACTIVE - 0 0 r=5 w=5 dec=<nil>",
	}, describedIndexes(t, desc, "GlobalSecondaryIndexes"), "DeleteTable")
}
