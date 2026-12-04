package value_test

import (
	"maps"
	"math/rand/v2"
	"strings"
	"testing"

	api "github.com/kylecannon/gostack/internal/api/dynamodb"
	"github.com/kylecannon/gostack/internal/service/dynamodb/value"
	"github.com/stretchr/testify/require"
)

// samePackedOracle checks SamePacked on a and b packed in the same member
// order: when it knows, it answers as EqualItems does on the items.
func samePackedOracle(t *testing.T, a, b value.Item) (equal, known bool) {
	t.Helper()

	pa, pb := mustPack(t, a), mustPack(t, b)

	if value.EqualItems(a, b) {
		// What a put's Change.Changed tells apart by length alone.
		require.Len(t, pb, len(pa), "equal items pack to one length")
	}

	equal, known = value.SamePacked(pa, pb)
	if known {
		require.Equal(t, value.EqualItems(a, b), equal, "%s\n%s", pa.JSON(), pb.JSON())
	}

	back, backKnown := value.SamePacked(pb, pa)
	require.Equal(t, known, backKnown, "the same answer either way round")
	require.Equal(t, equal, back, "the same answer either way round")

	return equal, known
}

// Test_SamePacked: a scalar that differs, at the top or below, is known to
// differ without decoding; a set in another order is left to the decoded
// comparison.
func Test_SamePacked(t *testing.T) {
	t.Parallel()

	base := func() value.Item {
		return value.Item{
			"id":         {S: new("k")},
			`q"uo\te`:    {S: new("é\n\"")},
			"n":          {N: new("12.5")},
			"b":          {B: []byte(strings.Repeat("0123456789", 100))},
			"ss":         {SS: []string{"a", "b", "c"}},
			"m":          {M: value.Item{"x": {N: new("1")}, "l": {L: []api.AttributeValue{{S: new("e")}, {NULL: new(true)}}}}},
			"isNull":     {NULL: new(true)},
			"flag":       {BOOL: new(false)},
			"emptyList":  {L: []api.AttributeValue{}},
			"emptyMap":   {M: value.Item{}},
			"emptyBytes": {B: []byte{}},
		}
	}

	for name, change := range map[string]func(value.Item){
		"string":       func(it value.Item) { it["id"] = api.AttributeValue{S: new("j")} },
		"number":       func(it value.Item) { it["n"] = api.AttributeValue{N: new("12.6")} },
		"type":         func(it value.Item) { it["n"] = api.AttributeValue{S: new("12.5")} },
		"binary":       func(it value.Item) { it["b"] = api.AttributeValue{B: []byte("x")} },
		"flag":         func(it value.Item) { it["flag"] = api.AttributeValue{BOOL: new(true)} },
		"nested":       func(it value.Item) { it["m"].M["x"] = api.AttributeValue{N: new("2")} },
		"list element": func(it value.Item) { it["m"].M["l"].L[1] = api.AttributeValue{BOOL: new(true)} },
		"list longer": func(it value.Item) {
			it["m"].M["l"] = api.AttributeValue{L: []api.AttributeValue{{S: new("e")}, {NULL: new(true)}, {N: new("1")}}}
		},
		"empty list filled": func(it value.Item) {
			it["emptyList"] = api.AttributeValue{L: []api.AttributeValue{{N: new("1")}}}
		},
		"empty map filled": func(it value.Item) { it["emptyMap"] = api.AttributeValue{M: value.Item{"a": {N: new("1")}}} },
		"attribute gone":   func(it value.Item) { delete(it, "isNull") },
	} {
		item := base()
		change(item)

		equal, known := samePackedOracle(t, base(), item)
		require.True(t, known, name)
		require.False(t, equal, name)
	}

	equal, known := samePackedOracle(t, base(), base())
	require.True(t, known)
	require.True(t, equal)

	reordered := base()
	reordered["ss"] = api.AttributeValue{SS: []string{"c", "a", "b"}}

	_, known = samePackedOracle(t, base(), reordered)
	require.False(t, known, "a set in another order is left to the decoded comparison")

	equal, known = value.SamePacked("", "")
	require.True(t, equal && known)

	equal, known = value.SamePacked("", mustPack(t, base()))
	require.True(t, known)
	require.False(t, equal)
}

// Test_SamePacked_memberOrder: an item packed from a request keeps the
// request's member order, at the top and in a map, so it can hold an equal
// item in another order than Pack writes. SamePacked leaves that to the
// decoded comparison, and never calls it a difference.
func Test_SamePacked_memberOrder(t *testing.T) {
	t.Parallel()

	var k value.JSONPacker

	for _, text := range []string{
		`{"z":{"S":"1"},"a":{"S":"2"}}`,
		`{"a":{"S":"2"},"z":{"S":"1"},"m":{"M":{"y":{"N":"1"},"b":{"N":"2"}}}}`,
		`{"a":{"S":"2"},"z":{"S":"1"},"s":{"NS":["2","1"]}}`,
	} {
		packed, ok := k.PackRequest([]byte(text))
		require.True(t, ok, text)

		item := value.Unpack(packed)
		canonical := mustPack(t, item)

		equal, known := value.SamePacked(packed, canonical)
		if known {
			require.True(t, equal, text)
		}

		require.True(t, value.EqualPacked(canonical, value.Unpack(packed)), text)
	}
}

// Test_SamePacked_random: on random items, against each other, against
// themselves and against a copy with one value changed, SamePacked answers as
// EqualItems does whenever it knows. An item it can put in order (mustPack)
// it knows equals itself; the rest pack in map order and may not.
func Test_SamePacked_random(t *testing.T) {
	t.Parallel()

	r := rand.New(rand.NewPCG(3, 5))
	knewSelf, fromJSON := 0, 0

	var k value.JSONPacker

	const items = 2000

	for range items {
		a, b := randomPackItem(r), randomPackItem(r)

		samePackedOracle(t, a, b)

		// Packed from a request's json, the item has the length Pack gives it.
		plain, err := value.Pack(a)
		require.NoError(t, err)

		if packed, ok := k.PackRequest([]byte(plain.JSON())); ok {
			require.Len(t, packed, len(plain), plain.JSON())

			fromJSON++
		}

		equal, known := samePackedOracle(t, a, maps.Clone(a))
		if known {
			require.True(t, equal)

			knewSelf++
		}

		for name := range a {
			changed := maps.Clone(a)
			changed[name] = randomPackValue(r, 2)

			samePackedOracle(t, a, changed)

			break
		}
	}

	require.Greater(t, knewSelf, items/4, "most items in order are known to equal themselves")
	require.Greater(t, fromJSON, items/4, "most items' json packs from a request")
}

// Test_SamePacked_allocates: comparing two packed items in place allocates
// nothing, whether they are equal or differ at the end.
func Test_SamePacked_allocates(t *testing.T) {
	item := value.Item{
		"id": {S: new("k")},
		"b":  {B: []byte(strings.Repeat("y", 4096))},
		"l":  {L: []api.AttributeValue{{M: value.Item{"s": {S: new("e")}}}, {BOOL: new(true)}}},
	}

	other := maps.Clone(item)
	other["b"] = api.AttributeValue{B: []byte(strings.Repeat("y", 4095) + "z")}

	a, b, c := mustPack(t, item), mustPack(t, maps.Clone(item)), mustPack(t, other)

	require.Zero(t, testing.AllocsPerRun(100, func() {
		if equal, known := value.SamePacked(a, b); !equal || !known {
			t.Fatal("not equal to its copy")
		}
	}))
	require.Zero(t, testing.AllocsPerRun(100, func() {
		if equal, known := value.SamePacked(a, c); equal || !known {
			t.Fatal("equal to an item that differs")
		}
	}))
}

// mustPack packs item with each map's names in byte order (value.Orderer),
// when JSONPacker takes the ordered json:
// Pack writes them in map order, so an item packed twice can hold them in
// two orders, which SamePacked leaves to the decoded comparison.
func mustPack(t *testing.T, item value.Item) value.Packed {
	t.Helper()

	p, err := value.Pack(item)
	require.NoError(t, err)

	var (
		o value.Orderer
		k value.JSONPacker
	)

	ordered, ok := k.Pack(o.Append(nil, p))
	if !ok {
		// JSONPacker takes less than Pack writes: an empty name in a map.
		return p
	}

	return ordered
}
