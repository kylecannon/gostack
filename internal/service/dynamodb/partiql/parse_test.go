//nolint:unqueryvet // the statements under test are PartiQL, SELECT * included
package partiql_test

import (
	"testing"

	api "github.com/kylecannon/gostack/internal/api/dynamodb"
	"github.com/kylecannon/gostack/internal/service/dynamodb/partiql"
	"github.com/stretchr/testify/require"
)

// Test_Parse_forms: every statement form parses to its kind, table, index,
// clauses and parameter count.
func Test_Parse_forms(t *testing.T) {
	cases := []struct {
		name, src    string
		kind         partiql.StatementKind
		table, index string
		params       int
		returning    partiql.Returning
	}{
		{"select star", "SELECT * FROM t", partiql.Select, "t", "", 0, partiql.ReturnNone},
		{"select index", `SELECT a, b.c, d[1] FROM "t"."idx" WHERE a = ?`, partiql.Select, "t", "idx", 1, partiql.ReturnNone},
		{
			"select where forms", "select * from t where a between 1 and 2 and b in ['x', ?] or not c is missing " +
				"and d is not null and begins_with(e, 'x') and contains(f, 1) and attribute_type(g, 'S') and size(h) > 2;",
			partiql.Select, "t", "", 1, partiql.ReturnNone,
		},
		{"select order", "SELECT * FROM t WHERE id = 'h' ORDER BY sk DESC", partiql.Select, "t", "", 0, partiql.ReturnNone},
		{"insert", "INSERT INTO t VALUE {'id': ?, 'n': 1.5e3, 'b': true, 'z': null, 'l': [1, 'x'], " +
			"'m': {'k': 'v'}, 'ss': <<'a','b'>>, 'ns': <<1,2>>}", partiql.Insert, "t", "", 1, partiql.ReturnNone},
		{"update", "UPDATE t SET a = a + 1, l = list_append(l, [3]) SET s = set_add(s, <<'z'>>) REMOVE q " +
			"WHERE id = 'a' RETURNING MODIFIED NEW *", partiql.Update, "t", "", 0, partiql.ReturnModifiedNew},
		{"delete", "DELETE FROM t WHERE id = ? RETURNING ALL OLD *", partiql.Delete, "t", "", 1, partiql.ReturnAllOld},
		{"exists", "EXISTS(SELECT * FROM t WHERE id = 'a' AND n = 1)", partiql.Exists, "t", "", 0, partiql.ReturnNone},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := partiql.Parse(tc.src)
			require.NoError(t, err)
			require.Equal(t, tc.kind, s.Kind)
			require.Equal(t, tc.table, s.Table)
			require.Equal(t, tc.index, s.Index)
			require.Equal(t, tc.params, s.Params)
			require.Equal(t, tc.returning, s.Returning)
		})
	}
}

// Test_Parse_errors: DynamoDB Local's message for each statement it refuses
// to parse (verification/SQ-229 probes 1 and 2).
func Test_Parse_errors(t *testing.T) {
	const malformed = "Statement wasn't well formed, can't be processed: "

	cases := []struct{ name, src, want string }{
		{"misspelled", "SELEC * FROM t", malformed + "SELEC * FROM t"},
		{"no table", "SELECT * FROM", malformed + "SELECT * FROM"},
		{"open string", "SELECT * FROM t WHERE id = 'a", malformed + "SELECT * FROM t WHERE id = 'a"},
		{"empty", "", malformed},
		{"empty where", "SELECT * FROM t WHERE", malformed + "SELECT * FROM t WHERE"},
		{"dangling and", "SELECT * FROM t WHERE id = 'a' AND", malformed + "SELECT * FROM t WHERE id = 'a' AND"},
		{"star and name", "SELECT *, id FROM t", malformed + "SELECT *, id FROM t"},
		{"lone name", "SELEC", "Unsupported operation: VariableReference"},
		{"insert returning", "INSERT INTO t VALUE {'id': 'd'} RETURNING ALL OLD *", "RETURNING is not supported in INSERT"},
		{
			"delete returning new", "DELETE FROM t WHERE id = 'b' RETURNING ALL NEW *",
			"Invalid returning clause: RETURNING ALL NEW *. Only RETURNING ALL OLD * is allowed in DELETE statements.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := partiql.Parse(tc.src)

			var pe *partiql.Error

			require.ErrorAs(t, err, &pe)
			require.Equal(t, tc.want, pe.Message)
		})
	}
}

// Test_Parse_imageRefusals: statements of SQ-248 parity-diff r7 that the image
// refuses as it parses, with its message: a bare word it reserves, and a ? or
// MISSING that a tuple or list literal holds, named under the operand or item
// value that holds it, before a tuple's duplicate keys are checked.
func Test_Parse_imageRefusals(t *testing.T) {
	const malformed = "Statement wasn't well formed, can't be processed: "

	refused := []string{
		`SELECT "size", nothing FROM "gen" WHERE pk = 'b'`,
		`SELECT * FROM "gen" WHERE nothing[0] IS NOT MISSING`,
		`UPDATE "gen-scratch" SET nothing = 1e2 WHERE pk = 'q' AND sk = 1087`,
		`SELECT pk.l FROM "gen" WHERE size(nothing) > ?`,
		`SELECT * FROM "gen" WHERE NO`,
		`SELECT "size" FROM "missing" WHERE nums.x.l IS MISSING OR at`,
		`UPDATE "gen-scratch"size SET "size" = 1 WHERE pk = 'q'`,
	}

	for _, src := range refused {
		_, err := partiql.Parse(src)

		var pe *partiql.Error

		require.ErrorAs(t, err, &pe, src)
		require.Equal(t, malformed+src, pe.Message)
	}

	// Quoted, the words are names, and size( is a call.
	for _, src := range []string{
		`SELECT "nothing", "size" FROM "gen" WHERE size("nothing") > 1 AND "at" = 1`,
		`UPDATE "gen-scratch" SET "nothing" = 1 WHERE pk = 'q'`,
	} {
		_, err := partiql.Parse(src)
		require.NoError(t, err, src)
	}

	cases := []struct{ src, want string }{
		{
			`INSERT INTO "gen-scratch" VALUE {'pk': 'q', 'sk': 16, 'color': {'x': ?}}`,
			"Unsupported data type: Parameter under key root.x at 1:70:1",
		},
		{
			`SELECT * FROM "gen" WHERE sk IN [{'x': ?}, 'deep']`,
			"Unsupported data type: Parameter under key root.x at 1:40:1",
		},
		{
			`SELECT * FROM "gen" WHERE sk IN [0, [?, ?]]`,
			"Unsupported data type: Parameter under key root.0 at 1:38:1",
		},
		{
			`SELECT * FROM "gen" WHERE pk = 'b' OR begins_with("sk".l[0], [null, ['red', ?]])`,
			"Unsupported data type: Parameter under key root.1.1 at 1:77:1",
		},
		{
			`UPDATE "gen-scratch" SET pk[1] = list_append("size"[0], {'l': [null, ?]}) WHERE pk = 'q'`,
			"Unsupported data type: Parameter under key root.l.1 at 1:70:1",
		},
		{
			`SELECT * FROM "gen" WHERE sk BETWEEN ? AND [?, 0.0000001]`,
			"Unsupported data type: Parameter under key root.0 at 1:45:1",
		},
		{
			`INSERT INTO "gen-scratch" VALUE {'pk': 'q', 'sk': 456, 'l': [1e2, MISSING]}`,
			"Unsupported data type: LiteralMissing under key root.1 at 1:67:7",
		},
		{
			`INSERT INTO "gen-scratch" VALUE {'pk': 'q', 'sk': 1306, 'name': {'l': null}, 'name': [MISSING, 'a']}`,
			"Unsupported data type: LiteralMissing under key root.0 at 1:87:7",
		},
	}

	// The statement parses and carries the refusal, which its caller answers
	// after the statement's own checks.
	for _, tc := range cases {
		s, err := partiql.Parse(tc.src)
		require.NoError(t, err, tc.src)

		var pe *partiql.Error

		require.ErrorAs(t, s.Literal, &pe, tc.src)
		require.Equal(t, tc.want, pe.Message, tc.src)
	}

	// A ? that an operand, an item value or a bag holds directly is a value.
	for _, src := range []string{
		`INSERT INTO "gen-scratch" VALUE {'pk': ?, 'sk': 1, 's': <<?, 'a'>>}`,
		`SELECT * FROM "gen" WHERE sk IN [?, 'deep'] AND pk = ?`,
	} {
		s, err := partiql.Parse(src)
		require.NoError(t, err, src)
		require.NoError(t, s.Literal, src)
	}
}

// Test_Value_errors: the item values DynamoDB Local refuses, with their
// messages and positions (verification/SQ-229 probes 1 and 4).
func Test_Value_errors(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{
			"duplicate key", "INSERT INTO t VALUE {'id': 'e', 'id': 'f'}",
			"Duplicate keys in tuple. Key: id under root at 1:33:4",
		},
		{"empty bag", "INSERT INTO t VALUE {'id': 'j', 's': <<>>}", "Empty bags are not supported at 1:38:2"},
		{
			"mixed bag", "INSERT INTO t VALUE {'id': 'j', 's': <<1,'a'>>}",
			"Unsupported data type in Bag. DynamoDB only supports either numbers or strings in bags",
		},
		{"repeated string", "INSERT INTO t VALUE {'id': 'j', 's': <<'a','a'>>}", "Input collection contains duplicates"},
		{
			"missing", "INSERT INTO t VALUE {'id': 'k', 'm': MISSING}",
			"Unsupported data type: MISSING under key root at 1:38:7",
		},
		{
			// A token's length counts characters, as the image's does: 'é' is 3 (SQ-418).
			"key of characters", "INSERT INTO t VALUE {'é': 'e', 'é': 'f'}",
			"Duplicate keys in tuple. Key: é under root at 1:32:3",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := partiql.Parse(tc.src)
			require.NoError(t, err)

			_, err = partiql.Value(s.Value, nil, "")

			var pe *partiql.Error

			require.ErrorAs(t, err, &pe)
			require.Equal(t, tc.want, pe.Message)
		})
	}
}

// Test_Value_imageOrder: the LocalStack image's answers in SQ-248 parity-diff
// r15. A repeated key whose value it cannot convert is refused for the value,
// an operation in a bag for the bag's types, an operation as an item's value
// by its operator.
func Test_Value_imageOrder(t *testing.T) {
	params := []api.AttributeValue{{NULL: new(true)}}
	cases := []struct{ name, src, want string }{
		{
			"seed 3695", `INSERT INTO "gen-scratch" VALUE {'pk': 'q', 'sk': 3695, 'flag': ?, 'flag': MISSING}`,
			"Unsupported data type: MISSING under key root at 1:76:7",
		},
		{
			"seed 4766", `INSERT INTO "gen-scratch" VALUE {'pk': 'q', 'sk': 4766, 'bin': {'c': <<1, -0>>}, 'bin': MISSING}`,
			"Unsupported data type: MISSING under key root at 1:89:7",
		},
		{
			"seed 3225",
			`INSERT INTO "gen-scratch" VALUE {'pk': 'q', 'sk': 3225, ` +
				`'size': <<99999999999999999999999999999999999999 -1>>, 'missing': 'common'}`,
			"Unsupported data type in Bag. DynamoDB only supports either numbers or strings in bags at 1:106:1",
		},
		{
			"seed 9406",
			`INSERT INTO "gen-scratch" VALUE {'pk': 'q', 'sk': 9406, 'l': 999999999999999999999999999999 = 99999999, 'size': ?}`,
			"Unsupported data type: = under key root at 1:93:1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := partiql.Parse(tc.src)
			require.NoError(t, err)

			_, err = partiql.Value(s.Value, params, "")

			var pe *partiql.Error

			require.ErrorAs(t, err, &pe)
			require.Equal(t, tc.want, pe.Message)
		})
	}
}

// Test_Parse_leadingDot: the image reads a number that starts with its point
// (SQ-248 parity-diff r15, seeds 8035 and 9156); a dot after a name still
// steps into a path.
func Test_Parse_leadingDot(t *testing.T) {
	s, err := partiql.Parse(`INSERT INTO "gen-scratch" VALUE {'pk': 'q', 'sk': 9156, 'a.b': .0, 'l': <<2, 3,.5>>}`)
	require.NoError(t, err)

	v, err := partiql.Value(s.Value, nil, "")
	require.NoError(t, err)
	require.Equal(t, ".0", *v.M["a.b"].N)
	require.Equal(t, []string{"2", "3", "0.5"}, v.M["l"].NS)

	_, err = partiql.Parse("SELECT a.5 FROM t")
	require.Error(t, err)
}

// Test_Parse_orderGaps: the forms the image takes that the parser once refused
// (SQ-418): a REMOVE of one path, a path step in quotes, an alias it parses and
// leaves to the caller to refuse, and a comment in a block.
func Test_Parse_orderGaps(t *testing.T) {
	s, err := partiql.Parse("UPDATE t REMOVE a REMOVE b.c SET d = 1, e = 2 WHERE id = 'a'")
	require.NoError(t, err)
	require.Len(t, s.Actions, 4)

	wantActions := []struct {
		path  partiql.Path
		value string
	}{
		{partiql.Path{{Name: "a"}}, ""},
		{partiql.Path{{Name: "b"}, {Name: "c"}}, ""},
		{partiql.Path{{Name: "d"}}, "1"},
		{partiql.Path{{Name: "e"}}, "2"},
	}
	for i, want := range wantActions {
		require.Equal(t, want.path, s.Actions[i].Path, i)

		if want.value == "" {
			require.Nil(t, s.Actions[i].Value, i)

			continue
		}

		require.Equal(t, partiql.LitNumber, s.Actions[i].Value.Literal.Kind, i)
		require.Equal(t, want.value, s.Actions[i].Value.Literal.Text, i)
	}

	for _, src := range []string{"UPDATE t REMOVE a, b WHERE id = 'a'", "UPDATE t REMOVE a, WHERE id = 'a'"} {
		_, err = partiql.Parse(src)
		require.EqualError(t, err, partiql.MsgNotWellFormed+src)
	}

	for _, step := range []string{"m['x']", `m["x"]`, "m[x]", "m.x"} {
		s, err = partiql.Parse("SELECT " + step + " FROM t")
		require.NoError(t, err, step)
		require.Equal(t, partiql.Path{{Name: "m"}, {Name: "x"}}, s.Projection[0], step)
	}

	s, err = partiql.Parse("SELECT m[1]['x'][2] FROM t")
	require.NoError(t, err)
	require.Equal(t, partiql.Path{{Name: "m"}, {Index: 1, IsIndex: true}, {Name: "x"}, {Index: 2, IsIndex: true}},
		s.Projection[0])

	// A step with no name parses: the image refuses it where the path is used.
	for _, src := range []string{"SELECT m[''] FROM t", `SELECT m[""] FROM t`} {
		s, err = partiql.Parse(src)
		require.NoError(t, err, src)
		require.True(t, s.Projection[0].HasEmptyStep(), src)
		require.Equal(t, partiql.Path{{Name: "m"}, {Name: ""}}, s.Projection[0], src)
	}

	for _, src := range []string{"SELECT m[' FROM t", "SELECT m[''  FROM t", "SELECT m['' FROM t"} {
		_, err = partiql.Parse(src)
		require.EqualError(t, err, partiql.MsgNotWellFormed+src, src)
	}

	aliases := map[string][2]bool{
		"SELECT a AS z FROM t": {true, false}, "SELECT a z, b FROM t": {true, false}, "SELECT a FROM t u": {true, true},
		"SELECT a FROM t AS u WHERE id = 1": {true, true}, "UPDATE t AS u SET a = 1": {true, true},
		"DELETE FROM t u WHERE id = 1": {true, true}, "SELECT a FROM t WHERE id = 1": {false, false},
	}
	for src, want := range aliases {
		s, err = partiql.Parse(src)
		require.NoError(t, err, src)
		require.Equal(t, want, [2]bool{s.Aliased, s.TableAliased}, src)
	}

	for _, src := range []string{"SELECT a AS FROM t", "SELECT * AS z FROM t", "SELECT a AS 'z' FROM t"} {
		_, err = partiql.Parse(src)
		require.EqualError(t, err, partiql.MsgNotWellFormed+src, src)
	}

	s, err = partiql.Parse("SELECT /* a\n*/ a /**/ FROM /*/ b */ t -- c /*\n WHERE /* d */ id = 'x/*y*/'")
	require.NoError(t, err)
	require.Equal(t, "t", s.Table)
	require.Equal(t, partiql.KindCompare, s.Where.Kind)
	require.Equal(t, partiql.LitString, s.Where.Args[1].Literal.Kind)
	require.Equal(t, "x/*y*/", s.Where.Args[1].Literal.Text, "a comment inside a string is the string's")

	for _, src := range []string{"SELECT a FROM t /* open", "SELECT a FROM t /*/", "SELECT /* /* */ */ a FROM t"} {
		_, err = partiql.Parse(src)
		require.EqualError(t, err, partiql.MsgNotWellFormed+src, src)
	}

	_, err = partiql.Parse("SELECT /* é\n😀 */ f(x) FROM t")
	require.EqualError(t, err, "Unexpected path component at 2:6:1")
}

// FuzzParse: no statement panics the parser or the value builder. A table
// name may be empty ("FROM \"\""); the lookup refuses it.
func FuzzParse(f *testing.F) {
	f.Add("SELECT * FROM t WHERE id = 'a'")
	f.Add("INSERT INTO t VALUE {'id': ?, 's': <<1, 2>>}")

	f.Fuzz(func(t *testing.T, src string) {
		s, err := partiql.Parse(src)
		if err != nil {
			return
		}

		require.LessOrEqual(t, s.Kind, partiql.Exists)

		if s.Value != nil {
			_, _ = partiql.Value(s.Value, nil, "")
		}
	})
}
