//nolint:unqueryvet // the statements under test are PartiQL, SELECT * included
package dynamodb_test

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	msgCollectionDuplicates = "Input collection contains duplicates"
	msgMissingCompared      = "MISSING must be compared using IS operator"
)

// Test_partiqlInsert_emptyName: an INSERT whose item names an attribute by the
// empty string answers as an empty path step would, where PutItem says "Empty attribute
// name" (SQ-248 parity-diff r15, seed 2306); a leading-dot number is read
// (seeds 8035, 9156).
func Test_partiqlInsert_emptyName(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	s.ok(t, opCreate, hashTable("emptyname"))

	s.fails(t, opStatement, `{"Statement":"INSERT INTO \"emptyname\" VALUE {'id': 'q', '': 2}"}`,
		"ValidationException", "Path component cannot be an empty string")
	s.ok(t, opStatement, `{"Statement":"INSERT INTO \"emptyname\" VALUE {'id': 'q', 'a.b': .0, 'l': <<2, 3,.5>>}"}`)
}

// Test_partiqlLiteral_rows replays the ExecuteStatement rows of parity-diff r10
// and r11 (SQ-248) whose answer turned on the order the image refuses a
// statement's parts in: every request parameter first, then the WHERE's
// literals and MISSING comparisons in the order it reads them, a bag's
// duplicates as it converts the bag, an unknown function's name after its
// literals. Each message is the LocalStack image's. No table is created: the
// image refuses each before it looks one up.
func Test_partiqlLiteral_rows(t *testing.T) {
	t.Parallel()

	s := newStack(t)

	rows := []struct {
		seed      int
		statement string
		params    string
		message   string
	}{
		{
			1194,
			`SELECT * FROM "gen"."byColor" WHERE pk = 'b' AND NOT color[3][1] = [[<<1e2, 0.0000001>>, ` +
				`?], MISSING] AND NOT sk.c[3] = 'red'`,
			`[{"NS":["0.0000001"]}]`,
			"Unsupported data type: Parameter under key root.0.1 at 1:90:1",
		},
		{
			3321,
			`SELECT * FROM "gen" WHERE pk = 'a' AND sk IN [<<'blue', 'deep'>>, [?, <<0, 0>>]] AND sk ` +
				`BETWEEN {'x': ''} AND 2`,
			`[{"NULL":true}]`,
			"Unsupported data type: Parameter under key root.0 at 1:68:1",
		},
		{
			4701,
			`SELECT * FROM "gen" WHERE pk = 'a' OR sk BETWEEN <<'t1', 'red'>> AND {'l': ?} OR sk IN ` +
				`[MISSING, <<1, 1>>]`,
			`[{"B":"b/8="}]`,
			"Unsupported data type: Parameter under key root.l at 1:76:1",
		},
		{
			6350,
			`SELECT color[2], "missing"[0] FROM "gen" WHERE flag[0][0] <> [?, MISSING] AND sk IN ` +
				`['x', [<<'b', 'b5'>>, ['x', {}]]]`,
			`[{"L":[{"N":"-1"},{"N":"99999999999999999999999999999999999999"}]}]`,
			"Unsupported data type: Parameter under key root.0 at 1:63:1",
		},
		{
			8042,
			`SELECT * FROM "missing" WHERE begins_ith(l.b, [<<'first', 'b5'>>, ?]) AND sk[0] = ?`,
			`[{"NULL":true},{"S":"b"}]`,
			"Unsupported data type: Parameter under key root.1 at 1:67:1",
		},
		{
			9134,
			`SELECT * FROM gen WHERE pk = 'b' AND begins_with(flag[0], 0.0000001) AND "color".b >= ` +
				`[?, MISSING]`,
			`[{"M":{"b":{"S":"deep"}}}]`,
			"Unsupported data type: Parameter under key root.0 at 1:88:1",
		},
		{
			483,
			`SELECT flag.b.l, "missing"[3], sk FROM "gen" WHERE attribute_type(pk.b[1], 'M') AND NOT ` +
				`color[0].x = [['a-item-1', ?], <<'a', ''>>]`,
			`[{"NS":["0","0.0000001","0.0000001"]}]`,
			msgCollectionDuplicates,
		},
		{
			663,
			`SELECT m[1].b, "tags" FROM gen WHERE pk = 'c' AND sk IN ['', [?, [?, []]]] AND ` +
				`contains("l".a[0], {'x': -1})`,
			`[{"S":"common"},{"SS":[]}]`,
			"One or more parameter values were invalid: An string set  may not be empty",
		},
		{
			761,
			`SELECT "size"[0], "m".a[1], flag.x[1] FROM gen WHERE size("a.b") > [[40, ?], ['deep', ` +
				`'b']]`,
			`[{"NS":["1e2","1e2"]}]`,
			msgCollectionDuplicates,
		},
		{
			810,
			`SELECT * FROM gen WHERE NOT "missing".c = [?, 0]`,
			`[{"L":[{"SS":["b","t1","x","b"]},{"N":"10"}]}]`,
			"One or more parameter values were invalid: Input collection [b, t1, x, b] contains duplicates",
		},
		{
			900,
			`SELECT pk[0].c, "size" FROM "gen" WHERE pk = 'a' AND sk IN ['common', {'b': ?}] AND ` +
				`size(color) > ?`,
			`[{"N":"-1"},{"NS":["1e2","40","40"]}]`,
			msgCollectionDuplicates,
		},
		{
			994,
			`SELECT "size", "missing"[0][0], "bin".l[3] FROM "missing" WHERE pk = 'b' AND ` +
				`attribute_type(m, 'B') AND tags[3] > [?, ?]`,
			`[{"NULL":true},{"NS":["-1","-1","1e2"]}]`,
			msgCollectionDuplicates,
		},
		{
			1793,
			`SELECT "missing".x FROM "gen"."byColor" WHERE sk IN [-0, [?, 'common']]`,
			`[{"NS":["0","0.0000001","2","2"]}]`,
			msgCollectionDuplicates,
		},
		{
			2602,
			`SELECT "flag", tags[2].a FROM "gen"."byColor" WHERE pk = 'c' AND sk IN ['t1', MISSING] ` +
				`AND "missing".c[1] <> [?, <<2, 10>>]`,
			`[{"B":"kP8="}]`,
			msgMissingCompared,
		},
		{
			2710,
			`SELECT * FROM "gen" WHERE pk = 'a' OR sk IN [?, [?, ` +
				`99999999999999999999999999999999999999]]`,
			`[{"S":"x"},{"L":[{"NS":["0","1.0","40","40"]},{"BOOL":false}]}]`,
			msgCollectionDuplicates,
		},
		{
			2981,
			`SELECT "color", nums[0].l, bin[0] FROM "gen" WHERE sk IN ` +
				`[[<<99999999999999999999999999999999999999, 40>>, <<10, 10>>], [{'l': -0}, ?]] OR ` +
				`"nums"[1] IS NOT NULL`,
			`[{"N":"1"}]`,
			msgCollectionDuplicates,
		},
		{
			3183,
			`SELECT * FROM "gen" WHERE sk BETWEEN <<'x', 'a-item-1'>> AND ['', ['b', ?]] AND sk ` +
				`BETWEEN <<10, 1.0>> AND null`,
			`[{"SS":["t1","x","x"]}]`,
			"One or more parameter values were invalid: Input collection [t1, x, x] contains duplicates",
		},
		{
			3763,
			`SELECT * FROM "gen" WHERE size(m[0]) > [0, ?] OR "name"[3] <> 40`,
			`[{"NS":[]}]`,
			"One or more parameter values were invalid: An number set  may not be empty",
		},
		{
			3903,
			`SELECT * FROM "gen" WHERE sk[3] IS NOT MISSING OR sk IN ['red', [<<'a-item-1', ` +
				`'a-item-1'>>, MISSING]]`,
			"",
			msgCollectionDuplicates,
		},
		{
			5002,
			`SELECT * FROM "gen" WHERE m[2].c = [?, ?] AND "a.b" IS NOT MISSING`,
			`[{"SS":["a-item-1","a-item-1"]},{"SS":["deep","t1"]}]`,
			"One or more parameter values were invalid: Input collection [a-item-1, a-item-1] contains duplicates",
		},
		{
			5221,
			`SELECT flag, l[1].c FROM "gen" WHERE pk = 'a' OR "a.b"[2][3] IS NOT MISSING OR sk IN ` +
				`[<<'deep', 'deep'>>, [?, ?]]`,
			`[{"BOOL":false},{"BOOL":true}]`,
			msgCollectionDuplicates,
		},
		{
			5354,
			`SELECT * FROM "gen" WHERE pk = 'b' OR sk IN ['t1', {'l': ?}] OR sk BETWEEN 'b5' AND ` +
				`<<-0, 10>>`,
			`[{"SS":[]}]`,
			"One or more parameter values were invalid: An string set  may not be empty",
		},
		{
			6812,
			`SELECT "size" FROM "missing" WHERE sk IN [?, ?] OR begins_with("name"[3], [[?, 2], ?])`,
			`[{"BOOL":true},{"M":{"a":{"S":"blue"}}},{"NS":[]},{"S":"t1"}]`,
			"One or more parameter values were invalid: An number set  may not be empty",
		},
		{
			7932,
			`SELECT color, "name".x[3] FROM "missing" WHERE size(sk.x) > {'l': <<-0, 0>>} OR sk IN ` +
				`[{'l': ?}, ?]`,
			`[{"BOOL":false},{"L":[{"N":"40"},{"S":"t1"}]}]`,
			msgCollectionDuplicates,
		},
		{
			8270,
			`SELECT * FROM "gen"."byColor" WHERE pk = 'b' AND sk BETWEEN true AND MISSING AND sk IN ` +
				`[[{'c': -1}, [?, -0]], ?]`,
			`[{"B":"zv8="},{"S":"t1"}]`,
			msgMissingCompared,
		},
		{
			8824,
			`SELECT "tags"[2][1], color[2].l FROM "gen"."byColor" WHERE sk BETWEEN <<'', ''>> AND [?, ` +
				`?] AND NOT flag = {'a': <<'a-item-1', 't1'>>}`,
			`[{"NULL":true},{"SS":["a","b5"]}]`,
			msgCollectionDuplicates,
		},
		{
			8880,
			`SELECT * FROM "gen"."byColor" WHERE NOT l.a = ? OR sk BETWEEN {'x': {'a': ?}} AND [null, ` +
				`?]`,
			`[{"NULL":true},{"SS":["a-item-1","b5","a-item-1","a-item-1"]},{"L":[{"N":"0"},{"NS":["1"]` +
				`}]}]`,
			"One or more parameter values were invalid: Input collection [a-item-1, b5, a-item-1, a-item-1] contains duplicates",
		},
		{
			9372,
			`SELECT color, flag.x.a, m FROM "gen" WHERE sk BETWEEN <<-0, 0>> AND ? OR NOT l = ` +
				`[[MISSING, 'b5'], ?]`,
			`[{"N":"-0"},{"SS":["","blue","t1","x"]}]`,
			msgCollectionDuplicates,
		},
		{
			9792,
			`SELECT pk[0], "color" FROM gen WHERE pk = 'a' AND attribute_type(sk[2][1], 'BOOL') AND ` +
				`sk BETWEEN [?, ?] AND {'b': 'common'}`,
			`[{"NS":["-0","0"]},{"SS":["common","deep","red","t1"]}]`,
			msgCollectionDuplicates,
		},
		// r13 and r14: a parameter before a duplicate projected name and
		// before an INSERT's own refusals; a bag of literals as it is read; an
		// unknown function of a SET after its literals; a number literal as
		// the image quotes it.
		{
			280,
			`SELECT pk.b.a, "pk".a, "a.b" FROM "gen"."byColor" WHERE "a.b".x[2] < ? AND ` +
				`attribute_type(bin.x, 'BOOL')`,
			`[{"SS":["x","x"]}]`,
			"One or more parameter values were invalid: Input collection [x, x] contains duplicates",
		},
		{
			1825,
			`INSERT INTO "gen-scratch" VALUE {'pk': 'q', 'sk': 1825, 'nums': {'a': ?}}`,
			`[{"SS":["b","red","red"]}]`,
			"One or more parameter values were invalid: Input collection [b, red, red] contains duplicates",
		},
		{
			9126,
			`INSERT INTO "gen-scratch" VALUE {'pk': 'q', 'm': ?}`,
			`[{"NS":["1","1.0"]}]`,
			msgCollectionDuplicates,
		},
		{
			9596,
			`INSERT INTO "gen-scratch" VALUE {'pk': 'q', 'sk': 9596, 'size': <<'', ''>>, 'color': ` +
				`[<<'b5', 'blue'>>, ?]}`,
			`[{"SS":["","b5"]}]`,
			msgCollectionDuplicates,
		},
		{
			6868,
			`UPDATE "gen-scratch" SET "bin" = list_ppend(nums, <<'common', 'common'>>) WHERE pk = 'q'`,
			"",
			msgCollectionDuplicates,
		},
		{
			6954,
			`SELECT pk, l FROM gen WHERE pk = 'a' AND sk BETWEEN 1e2 AND -0`,
			"",
			"The BETWEEN operator requires upper bound to be greater than or equal to lower bound; lower " +
				"bound operand: AttributeValue: {N:100}, upper bound operand: AttributeValue: {N:0}",
		},
		{
			6532,
			`SELECT pk, l FROM gen WHERE pk = 'a' AND sk BETWEEN 1.0 AND -0`,
			"",
			"The BETWEEN operator requires upper bound to be greater than or equal to lower bound; lower " +
				"bound operand: AttributeValue: {N:1.0}, upper bound operand: AttributeValue: {N:0}",
		},
	}

	for _, row := range rows {
		t.Run(strconv.Itoa(row.seed), func(t *testing.T) {
			t.Parallel()

			req := map[string]any{"Statement": row.statement}
			if row.params != "" {
				req["Parameters"] = json.RawMessage(row.params)
			}

			body, err := json.Marshal(req)
			require.NoError(t, err)

			s.fails(t, opStatement, string(body), "ValidationException", row.message)
		})
	}
}
