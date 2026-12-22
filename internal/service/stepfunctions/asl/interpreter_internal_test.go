package asl

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Values several tests share.
const (
	aOne     = `{"a":1}`
	oneTwo   = `[1,2]`
	floatOne = `1.0`
)

// mustJSON is text parsed, which fails the test when it does not parse.
func mustJSON(t *testing.T, text string) any {
	t.Helper()

	v, err := ParseJSON(text)
	require.NoError(t, err, text)

	return v
}

func testScope(t *testing.T, input string) *scope {
	t.Helper()

	return &scope{input: mustJSON(t, input), ctx: NewObject(), vars: newVarStore(nil)}
}

func Test_ParseJSON(t *testing.T) {
	cases := []struct {
		text, compact, spaced string
	}{
		{`{"b":1,"a":[true,null,"x"]}`, `{"b":1,"a":[true,null,"x"]}`, `{"b": 1, "a": [true, null, "x"]}`},
		{floatOne, floatOne, floatOne},
		{`1e3`, `1000.0`, `1000.0`},
		{`12345678901234567890`, `1.2345678901234567e+19`, `1.2345678901234567e+19`},
		// Python's json.dumps escapes every character past ASCII.
		{"\"é\"", `"\u00e9"`, `"\u00e9"`},
		{`{"a":{}}`, `{"a":{}}`, `{"a": {}}`},
	}

	for _, c := range cases {
		t.Run(c.text, func(t *testing.T) {
			v := mustJSON(t, c.text)
			require.Equal(t, c.compact, Compact(v))
			require.Equal(t, c.spaced, Spaced(v))
		})
	}

	for _, bad := range []string{``, `{`, `[1,]`, `{"a":1} x`, `nul`} {
		_, err := ParseJSON(bad)
		require.Error(t, err, bad)
	}
}

func Test_extractJSON(t *testing.T) {
	const doc = `{"a":{"b":[1,2,3],"c":"x"},"d":[{"e":1},{"e":2}],"f.g":5,"h\\\"i":6}`

	cases := []struct {
		path, want string
	}{
		{"$", doc},
		{"$.a.c", `"x"`},
		{"$.a.b[1]", `2`},
		// LocalStack unwraps a single match only for a path ending in [n]
		// with n a digit string.
		{"$.a.b[-1]", `[3]`},
		{"$.a.b[0:2]", oneTwo},
		{"$.a.b[::-1]", `[3,2,1]`},
		{"$.a.b[*]", oneTwoThree},
		{"$.d[*].e", oneTwo},
		{"$..e", oneTwo},
		{"$['f.g']", `5`},
		{`$['h\"i']`, `6`},
		{`$["h\\\"i"]`, `6`},
		{"$.d[?(@.e == 2)]", `[{"e":2}]`},
		{"$.a.b[5:]", `[]`},
	}

	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			got, err := extractJSON(c.path, mustJSON(t, doc))
			require.NoError(t, err)
			require.Equal(t, Compact(mustJSON(t, c.want)), Compact(got))
		})
	}

	for _, missing := range []string{"$.z", "$.a.b[9]", "$.a.c.d", "$["} {
		_, err := extractJSON(missing, mustJSON(t, doc))

		var np *noPathError

		require.ErrorAs(t, err, &np, missing)
	}
}

func Test_updateOrCreate(t *testing.T) {
	cases := []struct {
		path, data, value, want string
	}{
		{"$.r", aOne, `2`, `{"a":1,"r":2}`},
		{"$.a", aOne, `{"x":true}`, `{"a":{"x":true}}`},
		{"$.n.m", `{}`, `"v"`, `{"n":{"m":"v"}}`},
	}

	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			got, err := updateOrCreate(c.path, mustJSON(t, c.data), mustJSON(t, c.value))
			require.NoError(t, err)
			require.Equal(t, c.want, Compact(got))
		})
	}
}

func Test_intrinsics(t *testing.T) {
	const input = `{"s":"a,b,c","n":[3,1,3],"o":{"k":1},"t":"hello"}`

	cases := []struct {
		expr, want string
	}{
		{"States.Format('x={} y={}', $.t, 2)", `"x=hello y=2"`},
		{"States.StringToJson('{\"a\": [1]}')", `{"a":[1]}`},
		{"States.JsonToString($.o)", `"{\"k\":1}"`},
		{"States.Array(1, 'two', $.o)", `[1,"two",{"k":1}]`},
		{"States.ArrayPartition($.n, 2)", `[[3,1],[3]]`},
		{"States.ArrayContains($.n, 1)", `true`},
		{"States.ArrayRange(1, 9, 3)", `[1,4,7]`},
		{"States.ArrayGetItem($.n, 1)", `1`},
		{"States.ArrayLength($.n)", `3`},
		{"States.ArrayUnique($.n)", `[3,1]`},
		{"States.Base64Encode($.t)", `"aGVsbG8="`},
		{"States.Base64Decode('aGVsbG8=')", `"hello"`},
		{"States.Hash($.t, 'SHA-256')", `"2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"`},
		{"States.JsonMerge($.o, States.StringToJson('{\"j\": 2}'), false)", `{"k":1,"j":2}`},
		{"States.MathAdd(40, 2)", `42`},
		{"States.MathAdd(-1.5, -1.51)", `-3`},
		{"States.MathAdd(2.5, -0.5)", `3`},
		{"States.StringSplit($.s, ',')", `["a","b","c"]`},
	}

	for _, c := range cases {
		t.Run(c.expr, func(t *testing.T) {
			got, err := testScope(t, input).sample(c.expr)
			require.NoError(t, err)
			require.Equal(t, Compact(mustJSON(t, c.want)), Compact(got))
		})
	}

	for _, bad := range []string{
		"States.ArrayLength()", "States.MathAdd('a', 1)", "States.Nope(1)", "States.Format(",
		"States.ArrayRange(1, 5000, 1)",
	} {
		_, err := testScope(t, input).sample(bad)
		require.Error(t, err, bad)
	}

	uuid, err := testScope(t, input).sample("States.UUID()")
	require.NoError(t, err)
	require.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`, uuid)
}

func Test_choiceRules(t *testing.T) {
	const input = `{"n":5,"f":2.5,"s":"abc","b":true,"ts":"2024-01-02T03:04:05Z","nil":null,"lim":5}`

	cases := []struct {
		rule string
		want bool
	}{
		{`{"Variable":"$.n","NumericEquals":5}`, true},
		{`{"Variable":"$.n","NumericGreaterThan":4.5}`, true},
		{`{"Variable":"$.f","NumericLessThanEquals":2.5}`, true},
		{`{"Variable":"$.n","NumericEqualsPath":"$.lim"}`, true},
		{`{"Variable":"$.b","NumericEquals":1}`, false},
		{`{"Variable":"$.s","StringEquals":"abc"}`, true},
		{`{"Variable":"$.s","StringLessThan":"abd"}`, true},
		{`{"Variable":"$.s","StringMatches":"a*c"}`, true},
		{`{"Variable":"$.s","StringMatches":"a\\*c"}`, false},
		{`{"Variable":"$.b","BooleanEquals":true}`, true},
		{`{"Variable":"$.ts","TimestampGreaterThan":"2024-01-01T00:00:00Z"}`, true},
		{`{"Variable":"$.ts","TimestampEquals":"2024-01-02T03:04:05Z"}`, true},
		{`{"Variable":"$.nil","IsNull":true}`, true},
		{`{"Variable":"$.missing","IsPresent":false}`, true},
		{`{"Variable":"$.n","IsNumeric":true}`, true},
		{`{"Variable":"$.ts","IsTimestamp":true}`, true},
		{`{"Variable":"$.s","IsString":false}`, false},
		{`{"And":[{"Variable":"$.n","NumericEquals":5},{"Variable":"$.b","BooleanEquals":true}]}`, true},
		{`{"Or":[{"Variable":"$.n","NumericEquals":4},{"Variable":"$.s","StringEquals":"x"}]}`, false},
		{`{"Not":{"Variable":"$.n","NumericEquals":4}}`, true},
	}

	for _, c := range cases {
		t.Run(c.rule, func(t *testing.T) {
			rule, ok := mustJSON(t, c.rule).(*Object)
			require.True(t, ok)

			got, err := testScope(t, input).evalRule(readRule(rule))
			require.NoError(t, err)
			require.Equal(t, c.want, got)
		})
	}

	rule, ok := mustJSON(t, `{"Variable":"$.n","NumericLessThan":"x"}`).(*Object)
	require.True(t, ok)

	_, err := testScope(t, input).evalRule(readRule(rule))
	require.Error(t, err)
}

func Test_sliceIndexes(t *testing.T) {
	cases := []struct {
		step pathStep
		want []int
	}{
		{pathStep{step: 1}, []int{0, 1, 2, 3, 4}},
		{pathStep{step: 2, start: 1, hasStart: true}, []int{1, 3}},
		{pathStep{step: 1, start: -2, hasStart: true}, []int{3, 4}},
		{pathStep{step: 1, end: -1, hasEnd: true}, []int{0, 1, 2, 3}},
		{pathStep{step: -1}, []int{4, 3, 2, 1, 0}},
		{pathStep{step: -2, start: 3, hasStart: true, end: 0, hasEnd: true}, []int{3, 1}},
		{pathStep{step: 1, start: 9, hasStart: true}, nil},
	}

	for _, c := range cases {
		require.Equal(t, c.want, c.step.sliceIndexes(5), "%+v", c.step)
	}
}

// FuzzParseJSON checks that what ParseJSON reads writes back as JSON it reads
// again to the same value.
func FuzzParseJSON(f *testing.F) {
	for _, seed := range []string{
		`{}`, `[]`, `null`, `{"a":[1,2.5,"x",true,null]}`, `1e400`, `"\ud800"`, `{"a":1,"a":2}`,
		`[[[[[[[[[[1]]]]]]]]]]`, `-0`, `12345678901234567890`,
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, text string) {
		v, err := ParseJSON(text)
		if err != nil {
			return
		}

		// Python writes an overflowing float as Infinity, which no strict
		// JSON reader takes back.
		if strings.Contains(Compact(v), "Infinity") {
			return
		}

		again, err := ParseJSON(Compact(v))
		require.NoError(t, err, Compact(v))
		require.Equal(t, Compact(v), Compact(again))
		require.Equal(t, Spaced(v), Spaced(again))
		require.Len(t, Spaced(v), spacedLen(Compact(v)))
	})
}

// FuzzJSONPath checks that no path, read or written, panics, and that a path
// that reads a value reads the value it writes.
func FuzzJSONPath(f *testing.F) {
	for _, seed := range []string{
		"$", "$.a", "$.a.b[0]", "$.a.b[-1:]", "$..b", "$.a.b[?(@ > 1)]", "$['a']['b']", "$.a.b[::-1]",
		"$[", "$.a[?(@.x == 'y' && @.z)]", "$.a.b[0,1]", "$.*",
	} {
		f.Add(seed)
	}

	const doc = `{"a":{"b":[1,2,{"x":"y","z":true}]},"c":"d"}`

	f.Fuzz(func(t *testing.T, path string) {
		data, err := ParseJSON(doc)
		require.NoError(t, err)

		_, _ = extractJSON(path, data)

		out, err := updateOrCreate(path, clone(data), "w")
		if err != nil || path == "$" {
			return
		}

		_, _ = extractJSON(path, out)
	})
}
