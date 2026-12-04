package table_test

import (
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/service/dynamodb/table"
	"github.com/kylecannon/gostack/internal/service/dynamodb/value"
	"github.com/stretchr/testify/require"
)

func packed(t *testing.T, item value.Item) value.Packed {
	t.Helper()

	p, err := value.Pack(item)
	require.NoError(t, err)

	return p
}

func noCondition(value.Packed) error { return nil }

// indexQ is the index the tests add.
const indexQ = "byQ"

// Test_Table_WritePackedKeys_indexAddedSinceCheck: an index published between
// CheckPacked and the write has its key read from the item and checked under
// the lock: an item whose attribute does not fit the new index's key type is
// refused, and one that fits is indexed.
func Test_Table_WritePackedKeys_indexAddedSinceCheck(t *testing.T) {
	t.Parallel()

	key := table.KeySchema{Hash: table.KeyAttribute{Name: "pk", Type: "S"}}
	qKey := table.KeySchema{Hash: table.KeyAttribute{Name: "q", Type: "S"}}
	byQ := table.IndexSpec{Name: indexQ, Global: true, Key: qKey}

	tbl := table.New(key, nil)

	wrong := packed(t, value.Item{"pk": s("a"), "q": n("1")})
	keys, err := tbl.CheckPacked(wrong)
	require.NoError(t, err, "no index keys q yet")

	tbl.AddIndex(byQ)

	_, err = tbl.WritePackedKeys(keys, wrong, noCondition)
	require.Error(t, err, "q is a number, and byQ keys a string")

	fits := packed(t, value.Item{"pk": s("b"), "q": s("x")})
	keys, err = tbl.CheckPacked(fits)
	require.NoError(t, err)

	require.True(t, tbl.DropIndex(indexQ))
	tbl.AddIndex(byQ)

	change, err := tbl.WritePackedKeys(keys, fits, noCondition)
	require.NoError(t, err)
	require.Equal(t, "x", *change.New["q"].S)

	var got []string

	require.NoError(t, tbl.Scan(indexQ, nil, func(_ string, item value.Packed) bool {
		got = append(got, *value.Unpack(item)["pk"].S)

		return true
	}))
	require.Equal(t, []string{"b"}, got)
}

// Test_Change_Changed_packedInPlace: a put that holds its item packed alone
// is compared with the item it replaces in place: two items of one length
// that differ in a value allocate nothing to tell, and two equal items whose
// members come in another order are not a change.
func Test_Change_Changed_packedInPlace(t *testing.T) {
	big := strings.Repeat("x", 64<<10)

	var k value.JSONPacker

	pack := func(text string) value.Packed {
		p, ok := k.PackRequest([]byte(text))
		require.True(t, ok, text)

		return p
	}

	old := pack(`{"id":{"S":"a"},"d":{"S":"` + big + `"}}`)
	other := pack(`{"id":{"S":"a"},"d":{"S":"` + strings.Repeat("y", len(big)) + `"}}`)
	reordered := pack(`{"d":{"S":"` + big + `"},"id":{"S":"a"}}`)

	keys := value.Item{"id": s("a")}

	differs := table.Change{New: keys, OldPacked: old, NewPacked: other, NewKeys: true}
	require.True(t, differs.Changed())
	require.Zero(t, testing.AllocsPerRun(20, func() {
		if !differs.Changed() {
			t.Fatal("no change")
		}
	}))

	same := table.Change{New: keys, OldPacked: old, NewPacked: reordered, NewKeys: true}
	require.False(t, same.Changed())

	// Members in another order and a value of another length: told apart by
	// the length alone, with nothing unpacked.
	longer := pack(`{"d":{"S":"` + big + `z"},"id":{"S":"a"}}`)

	grown := table.Change{New: keys, OldPacked: old, NewPacked: longer, NewKeys: true}
	require.True(t, grown.Changed())
	require.Zero(t, testing.AllocsPerRun(20, func() {
		if !grown.Changed() {
			t.Fatal("no change")
		}
	}))
}
