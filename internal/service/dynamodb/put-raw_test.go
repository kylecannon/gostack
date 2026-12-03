package dynamodb_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"

	api "github.com/kylecannon/gostack/internal/api/dynamodb"
	"github.com/kylecannon/gostack/internal/protocol/awsjson"
	"github.com/kylecannon/gostack/internal/service/dynamodb/value"
	"github.com/stretchr/testify/require"
)

// putRawCases are the json of an item a PutItem takes from the request as
// json, valid or not, packed from the json or left to the typed path.
func putRawCases() map[string]string {
	big := strings.Repeat("x", 400<<10)

	return map[string]string{
		"compact":       `{"id":{"S":"a"},"d":{"S":"x"}}`,
		"spaced":        ` { "id" : { "S" : "a" } , "d" : { "L" : [ { "N" : "1" } , { "NULL" : true } ] } } `,
		"emptyItem":     `{}`,
		"nestedItems":   `{"id":{"S":"a"},"m":{"M":{"k":{"M":{"j":{"BOOL":false}}}}},"ss":{"SS":["b","a"]}}`,
		"escapes":       `{"id":{"S":"a\"\\\n"},"d":{"S":"é 😀"}}`,
		"number":        `{"id":{"S":"a"},"n":{"N":"1.0"}}`,
		"bigNumber":     `{"id":{"S":"a"},"n":{"N":"1E+2"}}`,
		"repeatedName":  `{"id":{"S":"a"},"d":{"S":"1"},"d":{"S":"2"}}`,
		"repeatedInner": `{"id":{"S":"a"},"m":{"M":{"k":{"S":"1"},"k":{"S":"2"}}}}`,
		"keyMissing":    `{"d":{"S":"x"}}`,
		"keyType":       `{"id":{"N":"1"}}`,
		"keyEmpty":      `{"id":{"S":""}}`,
		"keyLong":       `{"id":{"S":"` + strings.Repeat("k", 2049) + `"}}`,
		"tooLarge":      `{"id":{"S":"a"},"d":{"S":"` + big + `"}}`,
		"large":         `{"id":{"S":"a"},"d":{"S":"` + big[:399<<10] + `"}}`,
		"notAnObject":   `[1]`,
		"typeError":     `{"id":{"S":5}}`,
		"twoTypes":      `{"id":{"S":"a","N":"1"}}`,
		"noType":        `{"id":{}}`,
		"emptyName":     `{"":{"S":"a"},"id":{"S":"a"}}`,
		"badBase64":     `{"id":{"S":"a"},"b":{"B":"AQ"}}`,
		"emptySet":      `{"id":{"S":"a"},"s":{"SS":[]}}`,
		"null":          `null`,
	}
}

// putOutcome is what a put and the reads after it show.
type putOutcome struct {
	err      string
	response string
	item     string
	changed  int64
	records  int
}

// putWith runs put twice, the second time an unchanged item, against a fresh
// table and reports what shows.
func putWith(t *testing.T, put func(s *stack, withKeys bool) (*api.PutItemOutput, error)) putOutcome {
	t.Helper()

	s := newStack(t)
	s.ok(t, opCreate, fmt.Sprintf(streamTable, "NEW_AND_OLD_IMAGES"))

	var got putOutcome

	out, err := put(s, true)
	if err != nil {
		got.err = err.Error()
	} else {
		encoded, merr := awsjson.Marshal(out)
		require.NoError(t, merr)

		got.response = string(encoded)
	}

	_, err = put(s, true)
	if err != nil {
		got.err += "|" + err.Error()
	}

	// A stored item's members come in no one order, so the read is compared
	// by value, and by hash for the items too large to print.
	var read any

	body := s.call(t, usEast1, opGet, `{"TableName":"streamed","Key":{"id":{"S":"a"}},"ConsistentRead":true}`).body
	if json.Unmarshal([]byte(body), &read) != nil {
		read = body
	}

	canonical, merr := json.Marshal(read)
	require.NoError(t, merr)

	sum := sha256.Sum256(canonical)
	got.item = hex.EncodeToString(sum[:])
	got.changed = s.changed.Load()

	for _, r := range s.records(t, "streamed") {
		got.records++

		require.Len(t, r.Keys, 1, "a record names its key alone")
		require.NotEmpty(t, r.New.JSON()+r.Old.JSON())
	}

	return got
}

// Test_putItem_jsonItemAgreesWithTypedItem: an item the request leaves as json
// is put, whether it is packed from the json or decoded first, as the item the
// request would have decoded is: the same answer, error, stored item,
// stream records and changes.
func Test_putItem_jsonItemAgreesWithTypedItem(t *testing.T) {
	t.Parallel()

	for name, raw := range putRawCases() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			typed := putWith(t, func(s *stack, _ bool) (*api.PutItemOutput, error) {
				item, derr := awsjson.DecodeMember[map[string]api.AttributeValue]([]byte(raw))
				if derr != nil {
					return nil, derr
				}

				return s.provider.PutItem(streamCtx(t), &api.PutItemInput{
					TableName: new("streamed"), Item: item, ReturnConsumedCapacity: new("TOTAL"),
				})
			})
			fromJSON := putWith(t, func(s *stack, _ bool) (*api.PutItemOutput, error) {
				return s.provider.PutItem(streamCtx(t), &api.PutItemInput{
					TableName: new("streamed"), ItemJSON: []byte(raw), ReturnConsumedCapacity: new("TOTAL"),
				})
			})

			require.Equal(t, typed, fromJSON)
		})
	}
}

// Test_putItem_jsonItemStores: through the gateway, a body whose json is not
// compact puts the item it reads.
func Test_putItem_jsonItemStores(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	s.ok(t, opCreate, hashTable("tab1"))

	body := "{\"TableName\" : \"tab1\",\n \"Item\" : {\"id\" : {\"S\" : \"id1\"}, \"n\" : {\"N\" : \"7\"},\n" +
		" \"l\" : {\"L\" : [{\"S\" : \"a b\"}]}}, \"ReturnValues\": \"ALL_OLD\"}"
	require.Empty(t, s.ok(t, opPut, body))

	got := s.ok(t, opGet, getID1)[keyItem]
	require.Equal(t, "7", path(t, got, "n", "N"))
	require.Equal(t, "a b", path(t, got, "l", "L", 0, "S"))

	// The last of a repeated Item, and of a repeated name, is the one put.
	s.ok(t, opPut, `{"TableName":"tab1","Item":{"id":{"S":"zz"}},"Item":{"id":{"S":"id1"},"n":{"N":"1"},"n":{"N":"2"}}}`)
	require.Equal(t, "2", path(t, s.ok(t, opGet, getID1)[keyItem], "n", "N"))

	// A null item and a missing one are the null item, an Item that is not a
	// map is not read.
	for _, item := range []string{`"Item":null,`, ``} {
		s.fails(t, opPut, `{`+item+`"TableName":"tab1"}`, codeValidation, "Item to put in PutItem cannot be null")
	}

	got2 := s.call(t, usEast1, opPut, `{"TableName":"tab1","Item":[1]}`)
	require.Equal(t, http.StatusBadRequest, got2.status)
	require.Contains(t, got2.body, "SerializationException")
}

// Test_putItem_jsonItemIsHeldOnce: packing a large item from its json
// allocates the item once, for the packed copy: the decoded item the typed
// path holds beside it is not made.
func Test_putItem_jsonItemIsHeldOnce(t *testing.T) {
	const size = 399 << 10

	body := `{"TableName":"tab1","Item":{"id":{"S":"k"},"d":{"S":"` + strings.Repeat("x", size) + `"}}}`

	pick := func(in *api.PutItemInput) (*map[string]api.AttributeValue, *[]byte) { return &in.Item, &in.ItemJSON }
	in, _, derr := awsjson.DecodeRawWithin([]byte(body), 1<<30, nil, pick)
	require.Nil(t, derr)
	require.Nil(t, in.Item)
	require.NotEmpty(t, in.ItemJSON)

	var packer value.JSONPacker

	_, ok := packer.PackRequest(in.ItemJSON)
	require.True(t, ok)

	const runs = 20

	var before, after runtime.MemStats

	runtime.ReadMemStats(&before)

	for range runs {
		_, ok = packer.PackRequest(in.ItemJSON)
		require.True(t, ok)
	}

	runtime.ReadMemStats(&after)
	require.Less(t, (after.TotalAlloc-before.TotalAlloc)/runs, uint64(size+size/20), "one copy of the item a pack")

	// Decoding the request makes no copy of it either.
	before = runtime.MemStats{}
	runtime.ReadMemStats(&before)

	for range runs {
		_, _, derr = awsjson.DecodeRawWithin([]byte(body), 1<<30, nil, pick)
		require.Nil(t, derr)
	}

	runtime.ReadMemStats(&after)
	require.Less(t, (after.TotalAlloc-before.TotalAlloc)/runs, uint64(size/2)+uint64(len(body)), "no copy of the item")
}
