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

	// ~ is a backslash: json escapes, written so that no tool reading this
	// file takes one for an escape of Go.
	escaped := strings.NewReplacer("~", `\`).Replace

	return map[string]string{
		// Runes escaped as boto3 escapes them, which the packer quotes again.
		"asciiEscaped": escaped(`{"id":{"S":"~u00e9"},"d":{"S":"~u65e5 ~ud83d~ude00 ~u0022~u005c~/~u000A~u0001"},` +
			`"~u00e9":{"SS":["~u00e8","e"]}}`),
		"asciiEscapedSetRepeat":  escaped(`{"id":{"S":"a"},"s":{"SS":["é","~u00e9"]}}`),
		"asciiEscapedNameRepeat": escaped(`{"id":{"S":"a"},"é":{"S":"1"},"~u00e9":{"S":"2"}}`),
		"loneSurrogate":          escaped(`{"id":{"S":"~ud800"}}`),
		"badEscape":              escaped(`{"id":{"S":"~q"}}`),
		"controlByte":            "{\"id\":{\"S\":\"a\nb\"}}",
		"notJSON":                `{"id":{"S":"a"},"d":{"S":tru}}`,
		"compact":                `{"id":{"S":"a"},"d":{"S":"x"}}`,
		"spaced":                 ` { "id" : { "S" : "a" } , "d" : { "L" : [ { "N" : "1" } , { "NULL" : true } ] } } `,
		"emptyItem":              `{}`,
		"nestedItems":            `{"id":{"S":"a"},"m":{"M":{"k":{"M":{"j":{"BOOL":false}}}}},"ss":{"SS":["b","a"]}}`,
		"escapes":                `{"id":{"S":"a\"\\\n"},"d":{"S":"é 😀"}}`,
		"number":                 `{"id":{"S":"a"},"n":{"N":"1.0"}}`,
		"bigNumber":              `{"id":{"S":"a"},"n":{"N":"1E+2"}}`,
		"repeatedName":           `{"id":{"S":"a"},"d":{"S":"1"},"d":{"S":"2"}}`,
		"repeatedInner":          `{"id":{"S":"a"},"m":{"M":{"k":{"S":"1"},"k":{"S":"2"}}}}`,
		"keyMissing":             `{"d":{"S":"x"}}`,
		"keyType":                `{"id":{"N":"1"}}`,
		"keyEmpty":               `{"id":{"S":""}}`,
		"keyLong":                `{"id":{"S":"` + strings.Repeat("k", 2049) + `"}}`,
		"tooLarge":               `{"id":{"S":"a"},"d":{"S":"` + big + `"}}`,
		"large":                  `{"id":{"S":"a"},"d":{"S":"` + big[:399<<10] + `"}}`,
		"notAnObject":            `[1]`,
		"typeError":              `{"id":{"S":5}}`,
		"twoTypes":               `{"id":{"S":"a","N":"1"}}`,
		"noType":                 `{"id":{}}`,
		"emptyName":              `{"":{"S":"a"},"id":{"S":"a"}}`,
		"badBase64":              `{"id":{"S":"a"},"b":{"B":"AQ"}}`,
		"emptySet":               `{"id":{"S":"a"},"s":{"SS":[]}}`,
		"null":                   `null`,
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

// indexedStreamTable is the table streamed, streamed as streamTable is, with
// an index keyed by d, a string, and one keyed by n, a number: a put checks
// and indexes those attributes too.
const indexedStreamTable = `{"TableName":"streamed","KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],` +
	`"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"},{"AttributeName":"d","AttributeType":"S"},` +
	`{"AttributeName":"n","AttributeType":"N"}],"GlobalSecondaryIndexes":[` +
	`{"IndexName":"by-d","KeySchema":[{"AttributeName":"d","KeyType":"HASH"}],"Projection":{"ProjectionType":"ALL"}},` +
	`{"IndexName":"by-n","KeySchema":[{"AttributeName":"n","KeyType":"HASH"}],` +
	`"Projection":{"ProjectionType":"KEYS_ONLY"}}],` +
	`"BillingMode":"PAY_PER_REQUEST","StreamSpecification":{"StreamEnabled":true,"StreamViewType":"NEW_AND_OLD_IMAGES"}}`

// putTables are the shapes of the table streamed the put cases run against.
var putTables = map[string]string{
	"hash":    fmt.Sprintf(streamTable, "NEW_AND_OLD_IMAGES"),
	"indexed": indexedStreamTable,
}

// putWith runs put twice, the second time an unchanged item, against a fresh
// table made by create and reports what shows.
func putWith(t *testing.T, create string, put func(s *stack, withKeys bool) (*api.PutItemOutput, error)) putOutcome {
	t.Helper()

	s := newStack(t)
	s.ok(t, opCreate, create)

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

	for shape, create := range putTables {
		for name, raw := range putRawCases() {
			t.Run(shape+"/"+name, func(t *testing.T) {
				t.Parallel()

				putAgrees(t, create, raw)
			})
		}
	}
}

// putAgrees puts raw, an item's json, packed from the json and decoded first,
// on a table made by create, and checks both show the same.
func putAgrees(t *testing.T, create, raw string) {
	t.Helper()

	typed := putWith(t, create, func(s *stack, _ bool) (*api.PutItemOutput, error) {
		item, derr := awsjson.DecodeMember[map[string]api.AttributeValue]([]byte(raw))
		if derr != nil {
			return nil, derr
		}

		return s.provider.PutItem(streamCtx(t), &api.PutItemInput{
			TableName: new("streamed"), Item: item, ReturnConsumedCapacity: new("TOTAL"),
		})
	})
	fromJSON := putWith(t, create, func(s *stack, _ bool) (*api.PutItemOutput, error) {
		return s.provider.PutItem(streamCtx(t), &api.PutItemInput{
			TableName: new("streamed"), ItemJSON: []byte(raw), ReturnConsumedCapacity: new("TOTAL"),
		})
	})

	require.Equal(t, typed, fromJSON)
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

	// A repeated Item is merged, as decoding the request merges it, and the
	// last of a repeated name is the one put.
	s.ok(t, opPut, `{"TableName":"tab1","Item":{"id":{"S":"zz"},"k":{"S":"kept"}},`+
		`"Item":{"id":{"S":"id1"},"n":{"N":"1"},"n":{"N":"2"}}}`)

	got = s.ok(t, opGet, getID1)[keyItem]
	require.Equal(t, "2", path(t, got, "n", "N"))
	require.Equal(t, "kept", path(t, got, "k", "S"))

	// A null item and a missing one are the null item, an Item that is not a
	// map is not read.
	for _, item := range []string{`"Item":null,`, ``} {
		s.fails(t, opPut, `{`+item+`"TableName":"tab1"}`, codeValidation, "Item to put in PutItem cannot be null")
	}

	got2 := s.call(t, usEast1, opPut, `{"TableName":"tab1","Item":[1]}`)
	require.Equal(t, http.StatusBadRequest, got2.status)
	require.Contains(t, got2.body, "SerializationException")

	// The reader leaves an Item it can find unread: one that is not valid
	// json is answered as a body that does not decode, before the table is
	// looked for, as decoding the body answered it.
	for _, table := range []string{tab1, "tab-none"} {
		for _, item := range []string{
			`{"id":{"S":"a"},"d":{"S":tru}}`, "{\"id\":{\"S\":\"a\nb\"}}", `{"id":{"S":"\ud800"}}`,
			`{"id":{"S":"\q"}}`, `{"id":{"S":"a"},"n":{"N":1.0}}`,
		} {
			got2 = s.call(t, usEast1, opPut, `{"TableName":"`+table+`","Item":`+item+`}`)
			require.Equal(t, http.StatusBadRequest, got2.status, item)
			require.Contains(t, got2.body, "SerializationException", item)
		}
	}
}

// Test_putItem_jsonItemIsHeldOnce: packing a large item from its json
// allocates the item once, for the packed copy: the decoded item the typed
// path holds beside it is not made.
func Test_putItem_jsonItemIsHeldOnce(t *testing.T) {
	const size = 399 << 10

	body := `{"TableName":"tab1","Item":{"id":{"S":"k"},"d":{"S":"` + strings.Repeat("x", size) + `"}}}`

	in, _, derr := awsjson.DecodeRawWithin([]byte(body), 1<<30, nil, "Item", splitPutItem)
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
		_, _, derr = awsjson.DecodeRawWithin([]byte(body), 1<<30, nil, "Item", splitPutItem)
		require.Nil(t, derr)
	}

	runtime.ReadMemStats(&after)
	require.Less(t, (after.TotalAlloc-before.TotalAlloc)/runs, uint64(size/2)+uint64(len(body)), "no copy of the item")
}

// putItemRead is api.PutItemInput as the generated reader reads it, with Item
// left as json.
type putItemRead struct {
	api.PutItemInput

	Item awsjson.RawMember `json:"Item"`
}

func splitPutItem(w *putItemRead) (*api.PutItemInput, *awsjson.RawMember, *[]byte) {
	return &w.PutItemInput, &w.Item, &w.ItemJSON
}

// Test_putItem_jsonItemStreamsChanges: a put of an item packed from its json
// leaves a stream record only when it changes the item stored: an equal item
// whose members come in another order, at the top, in a map or in a set,
// leaves none, and one that differs in a value, at the top or below, leaves a
// MODIFY record.
func Test_putItem_jsonItemStreamsChanges(t *testing.T) {
	t.Parallel()

	const first = `{"id":{"S":"a"},"n":{"N":"1"},"m":{"M":{"x":{"S":"1"},"y":{"NS":["1","2"]}}},"l":{"L":[{"S":"e"}]}}`

	for _, shape := range []string{"hash", "indexed"} {
		s := newStack(t)
		s.ok(t, opCreate, putTables[shape])

		put := func(item string) {
			t.Helper()
			s.ok(t, opPut, `{"TableName":"streamed","Item":`+item+`}`)
		}

		put(first)

		for _, equal := range []string{
			first,
			`{"l":{"L":[{"S":"e"}]},"m":{"M":{"x":{"S":"1"},"y":{"NS":["1","2"]}}},"n":{"N":"1"},"id":{"S":"a"}}`,
			`{"id":{"S":"a"},"n":{"N":"1"},"m":{"M":{"y":{"NS":["2","1"]},"x":{"S":"1"}}},"l":{"L":[{"S":"e"}]}}`,
		} {
			put(equal)
		}

		require.Len(t, s.records(t, "streamed"), 1, "%s: an equal item leaves no record", shape)

		// The same text escaped as boto3 escapes it, or not, is the same item.
		escaped := strings.NewReplacer("~", `\`).Replace

		put(`{"id":{"S":"a"},"d":{"S":"é 😀 \"q\""},"é":{"SS":["é","x"]}}`)
		put(escaped(`{"id":{"S":"a"},"d":{"S":"~u00e9 ~ud83d~ude00 ~u0022q~""},"~u00e9":{"SS":["~u00e9","x"]}}`))
		put(escaped(`{"id":{"S":"a"},"~u00E9":{"SS":["x","~u00E9"]},"d":{"S":"~u00e9 ~uD83D~uDE00 ~"q~u0022"}}`))
		require.Len(t, s.records(t, "streamed"), 2, "%s: an item escaped another way leaves no record", shape)

		put(first)
		require.Len(t, s.records(t, "streamed"), 3, shape)

		for i, differs := range []string{
			`{"id":{"S":"a"},"n":{"N":"2"},"m":{"M":{"x":{"S":"1"},"y":{"NS":["1","2"]}}},"l":{"L":[{"S":"e"}]}}`,
			`{"id":{"S":"a"},"n":{"N":"2"},"m":{"M":{"x":{"S":"2"},"y":{"NS":["1","2"]}}},"l":{"L":[{"S":"e"}]}}`,
			`{"id":{"S":"a"},"n":{"N":"2"},"m":{"M":{"x":{"S":"2"},"y":{"NS":["1","3"]}}},"l":{"L":[{"S":"e"}]}}`,
			`{"id":{"S":"a"},"n":{"N":"2"},"m":{"M":{"x":{"S":"2"},"y":{"NS":["1","3"]}}},"l":{"L":[{"S":"f"}]}}`,
			`{"id":{"S":"a"},"n":{"N":"2"},"m":{"M":{"x":{"S":"2"},"y":{"NS":["1","3"]}}},"l":{"L":[]}}`,
		} {
			put(differs)

			records := s.records(t, "streamed")
			require.Len(t, records, i+4, "%s: %s", shape, differs)
			require.Equal(t, "MODIFY", records[i+3].Event.String(), "%s: %s", shape, differs)
		}
	}
}
