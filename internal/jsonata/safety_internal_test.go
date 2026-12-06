package jsonata

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// requireNoFlags fails when any array reachable from v still carries an
// evaluator flag.
func requireNoFlags(t *testing.T, v any) {
	t.Helper()
	seen, _ := objectsWithin(nil, v)
	for c := range seen {
		if a, ok := c.(*Array); ok {
			require.False(t, a.sequence || a.keepSingleton || a.cons || a.tupleStream || a.outerWrapper,
				"array %s carries a flag: %+v", show(a), *a)
		}
	}
}

func Test_Evaluate_leavesInputUnchanged(t *testing.T) {
	input := mustDecode(t, `{"a": [1], "b": [{"c": [2]}]}`)
	e, err := Compile(`[a[], b.c[], a[0][], $spread(a)]`, Options{})
	require.NoError(t, err)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 50 {
				_, err := e.Evaluate(context.Background(), input, nil)
				if err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	requireNoFlags(t, input)
}

func Test_Evaluate_resultReadsAsItsJSON(t *testing.T) {
	input := mustDecode(t, `{"items": [{"price": 5}], "pairs": [[1, 2]]}`)
	for _, expr := range []string{
		`{"a": items.price[]}`,
		`{"a": items.price}`,
		`{"a": pairs}`,
		`{"a": [items.price, items.price]}`,
	} {
		t.Run(expr, func(t *testing.T) {
			first, err := evalString(t, expr, input, nil)
			require.NoError(t, err)
			requireNoFlags(t, first)
			s, err := stringify(first, DefaultMaxLength)
			require.NoError(t, err)
			for _, then := range []string{"a", "a[0]", "a.$", "$count(a)"} {
				got, err := evalString(t, then, first, nil)
				require.NoError(t, err)
				want, err := evalString(t, then, mustDecode(t, s), nil)
				require.NoError(t, err)
				require.True(t, sameJSON(got, want), "%s: got %s, want %s", then, show(got), show(want))
			}
		})
	}
}

func Test_regex_nonSpaceInClass(t *testing.T) {
	got, err := evalString(t, `$match("a\n b", /[\s\S]+/).match`, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "a\n b", got)

	got, err = evalString(t, `$replace("a b c", /[^\S]/, "_")`, nil, nil)
	require.NoError(t, err)
	require.Equal(t, "a_b_c", got)
}

func Test_compareUTF16(t *testing.T) {
	// U+FF21 is one code unit, 0xFF21; U+1F600 starts with 0xD83D, so
	// JavaScript sorts the emoji first although its code point is higher.
	tests := []struct {
		expr string
		want string
	}{
		{`"Ａ" < "😀"`, `false`},
		{`"😀" < "Ａ"`, `true`},
		{`"a" < "ab"`, `true`},
		{`$sort(["Ａ", "😀", "a"])`, `["a","😀","Ａ"]`},
		{`[{"s": "Ａ"}, {"s": "😀"}]^(s).s`, `["😀","Ａ"]`},
	}
	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			got, err := evalString(t, tt.expr, nil, nil)
			require.NoError(t, err)
			require.True(t, sameJSON(got, mustDecode(t, tt.want)), "got %s", show(got))
		})
	}
}

func Test_longOperatorChain(t *testing.T) {
	got, err := evalString(t, "1"+strings.Repeat("+1", 1000), nil, nil)
	require.NoError(t, err)
	require.InDelta(t, 1001.0, got, 0)
}

func Test_Evaluate_recoversPanic(t *testing.T) {
	e, err := Compile(`$boom()`, Options{})
	require.NoError(t, err)
	require.NoError(t, e.RegisterFunction("boom", "", func(context.Context, []any) (any, error) { panic("boom") }))
	_, err = e.Evaluate(context.Background(), nil, nil)
	require.Error(t, err)
	var je *Error
	require.NotErrorAs(t, err, &je, "a panic must not read as a JSONata error")
	require.Contains(t, err.Error(), "internal error: boom")
}

func Test_FromGo_integers(t *testing.T) {
	for _, v := range []any{
		int(3), int8(3), int16(3), int32(3), int64(3),
		uint(3), uint8(3), uint16(3), uint32(3), uint64(3),
	} {
		require.Equal(t, any(3.0), FromGo(v), "%T", v)
	}
}

func Test_quotedString_isBounded(t *testing.T) {
	s := quotedString(strings.Repeat("é", 10000))
	require.LessOrEqual(t, len(s), maxMessageValue+8)
	require.True(t, strings.HasSuffix(s, `"...`), s[len(s)-10:])
}
