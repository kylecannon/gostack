package pyjson_test

import (
	"math"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/pyjson"
	"github.com/stretchr/testify/require"
)

func TestParseKeepsNumberKindsAndOrder(t *testing.T) {
	t.Parallel()

	v, err := pyjson.Parse(`{"b":1,"a":1.0,"c":[1e2,"é",null,true]}`)
	require.NoError(t, err)

	o, ok := v.(*pyjson.Object)
	require.True(t, ok)
	require.Equal(t, []string{"b", "a", "c"}, o.Keys())
	require.Equal(t, int64(1), o.Value("b"))
	require.InDelta(t, 1.0, o.Value("a"), 0)

	//nolint:testifylint // the exact text is the point.
	require.Equal(t, `{"b":1,"a":1.0,"c":[100.0,"\u00e9",null,true]}`, pyjson.Compact(v))
	//nolint:testifylint // the exact text is the point.
	require.Equal(t, `{"b": 1, "a": 1.0, "c": [100.0, "\u00e9", null, true]}`, pyjson.Spaced(v))

	_, err = pyjson.Parse(`{} []`)
	require.Error(t, err)
}

func TestObject(t *testing.T) {
	t.Parallel()

	o := pyjson.NewObject()
	o.Set("x", int64(1))
	o.Set("y", []any{pyjson.NewObject()})
	o.Set("x", int64(2))

	c, ok := pyjson.Copy(o).(*pyjson.Object)
	require.True(t, ok)

	o.Delete("x")
	require.Equal(t, []string{"y"}, o.Keys())
	require.Equal(t, []string{"x", "y"}, c.Keys(), "a copy keeps its own members")
	require.Equal(t, int64(2), c.Value("x"))
	require.Nil(t, c.Value("z"))
	require.Equal(t, 2, c.Len())
}

func TestFloat(t *testing.T) {
	t.Parallel()

	require.Equal(t, "1e+16", pyjson.Float(1e16))
	require.Equal(t, "0.0001", pyjson.Float(0.0001))
	require.Equal(t, "1e-05", pyjson.Float(0.00001))
}

// ReadsBack is right about each kind of value: Parse makes it again of the text
// Compact makes of it, or does not.
func TestReadsBack(t *testing.T) {
	t.Parallel()

	object := func(name string, v any) *pyjson.Object {
		o := pyjson.NewObject()
		o.Set(name, v)

		return o
	}

	deep := func(n int) any {
		var v any = int64(1)
		for range n {
			v = []any{v}
		}

		return v
	}

	long := pyjson.NewObject()
	for i := range 40 {
		long.Set(strings.Repeat("k", 40-i), int64(i))
	}

	for name, tt := range map[string]struct {
		v    any
		want bool
	}{
		"nothing":                   {nil, true},
		"a bool":                    {true, true},
		"the largest integer":       {int64(math.MaxInt64), true},
		"the smallest integer":      {int64(math.MinInt64), true},
		"an integer past 2^53":      {int64(1<<53 + 1), true},
		"a float that is whole":     {1.0, true},
		"a large whole float":       {1e22, true},
		"a float at the turn to e":  {1e16, true},
		"a small float":             {5e-324, true},
		"the largest float":         {math.MaxFloat64, true},
		"a float of many digits":    {0.1 + 0.2, true},
		"negative zero":             {math.Copysign(0, -1), true},
		"infinity":                  {math.Inf(1), false},
		"negative infinity":         {math.Inf(-1), false},
		"not a number":              {math.NaN(), false},
		"escapes":                   {"\"\\/\b\f\n\r\t\x00\x7f é \U0001f600 \ufffd </>", true},
		"JSON in a string":          {`{"a":"{\"b\":\"\\u00e9\\n\"}"}`, true},
		"a string not UTF-8":        {"a\xffb", false},
		"a name not UTF-8":          {object("a\xffb", nil), false},
		"the order of names":        {long, true},
		"an empty object and array": {[]any{pyjson.NewObject(), []any{}}, true},
		"one infinity inside":       {object("a", []any{int64(1), object("b", math.Inf(1))}), false},
		"as deep as may be":         {deep(pyjson.MaxDepth), true},
		"too deep":                  {deep(pyjson.MaxDepth + 1), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tt.want, pyjson.ReadsBack(tt.v))

			got, err := pyjson.Parse(pyjson.Compact(tt.v))
			if tt.want {
				require.NoError(t, err)
				require.Equal(t, tt.v, got)
				require.Equal(t, pyjson.Compact(tt.v), pyjson.Compact(got), "a negative zero keeps its sign")
			} else if err == nil {
				require.NotEqual(t, tt.v, got)
			}
		})
	}
}
