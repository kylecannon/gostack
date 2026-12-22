package pyjson_test

import (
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
