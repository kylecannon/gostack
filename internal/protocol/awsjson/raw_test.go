package awsjson_test

import (
	"encoding/json/jsontext"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/protocol/awsjson"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type rawIn struct {
	Name   *string           `json:"Name,omitzero"`
	Item   map[string]string `json:"Item,omitzero"`
	Other  map[string]string `json:"Other,omitzero"`
	Count  int32             `json:"Count,omitzero"`
	ItemJS []byte            `json:"-"`
}

// rawRead is rawIn as a generated reader reads it: Item left as json.
type rawRead struct {
	rawIn

	Item awsjson.RawMember `json:"Item"`
}

func splitItem(w *rawRead) (*rawIn, *awsjson.RawMember, *[]byte) {
	return &w.rawIn, &w.Item, &w.ItemJS
}

func decodeRawIn(body string) (*rawIn, bool, *awserr.Error) {
	return awsjson.DecodeRawWithin([]byte(body), 1<<20, nil, "Item", splitItem)
}

func Test_DecodeRawWithin_leavesTheMemberAsJSON(t *testing.T) {
	t.Parallel()

	in, lenient, err := decodeRawIn(` {"Name":"n", "Item" : {"a": {"S":"x"}} ,"Other":{"k":"v"},"Count":3}`)
	require.Nil(t, err)
	assert.False(t, lenient)
	assert.Nil(t, in.Item)
	assert.JSONEq(t, `{"a":{"S":"x"}}`, string(in.ItemJS))
	assert.Equal(t, "n", *in.Name)
	assert.Equal(t, map[string]string{"k": "v"}, in.Other, "another map of the type is decoded")
	assert.Equal(t, int32(3), in.Count)
}

func Test_DecodeRawWithin_isAViewOfTheBody(t *testing.T) {
	t.Parallel()

	body := []byte(`{"Item":{"a":"b"}}`)

	in, _, err := awsjson.DecodeRawWithin(body, 1<<20, nil, "Item", splitItem)
	require.Nil(t, err)
	require.JSONEq(t, `{"a":"b"}`, string(in.ItemJS))

	body[len(`{"Item":{"`)] = 'z'

	assert.JSONEq(t, `{"z":"b"}`, string(in.ItemJS), "the member's json shares the body's bytes")
}

func Test_DecodeRawWithin_nullAndAbsent(t *testing.T) {
	t.Parallel()

	for body, want := range map[string]string{
		`{"Item":null}`:                  "",
		`{}`:                             "",
		`{"Item":{"a":"b"},"Item":null}`: "",
		`{"Item":null,"Item":{"a":"b"}}`: `{"a":"b"}`,
	} {
		in, _, err := decodeRawIn(body)
		require.Nil(t, err, body)
		assert.Equal(t, want, string(in.ItemJS), body)
		assert.Nil(t, in.Item, body)
	}
}

// A member given twice is merged by decoding, so the body is decoded whole
// and the input is the decoded one.
func Test_DecodeRawWithin_repeatedMemberDecodes(t *testing.T) {
	t.Parallel()

	for body, want := range map[string]map[string]string{
		`{"Item":{"a":"b"},"Item":{"c":"d"}}`:             {"a": "b", "c": "d"},
		`{"Item":{"a":"b"},"Item":{}}`:                    {"a": "b"},
		`{"Item":{"a":"b"},"Item":{"a":"c"},"Count":"7"}`: {"a": "c"},
	} {
		in, _, err := decodeRawIn(body)
		require.Nil(t, err, body)
		assert.Nil(t, in.ItemJS, body)
		assert.Equal(t, want, in.Item, body)

		decoded, derr := awsjson.Decode[rawIn]([]byte(body))
		require.Nil(t, derr, body)
		assert.Equal(t, decoded.Item, in.Item, "as decoding the whole body gives: %s", body)
	}

	// A null between the two starts the member afresh, as it does decoding.
	in, _, err := decodeRawIn(`{"Item":{"a":"b"},"Item":null,"Item":{"c":"d"}}`)
	require.Nil(t, err)
	assert.JSONEq(t, `{"c":"d"}`, string(in.ItemJS))
}

func Test_DecodeRawWithin_readsLeniently(t *testing.T) {
	t.Parallel()

	in, lenient, err := decodeRawIn(`{"Item":{"a":"b"},"Count":"7"}`)
	require.Nil(t, err)
	assert.True(t, lenient)
	assert.Equal(t, int32(7), in.Count)
	assert.JSONEq(t, `{"a":"b"}`, string(in.ItemJS))
}

func Test_DecodeRawWithin_refusesBadJSON(t *testing.T) {
	t.Parallel()

	for _, body := range []string{
		`{"Item":{"a":`, `{"Item":{"a":"b"}} x`, `{"Item":{"a":"b"},}`, `[1]`, `{"Item":{"a":"b"},"Name":tru}`,
		`{"Item":{"a":"b"} "Name":"n"}`, `{"Item":{"a":"b"},"Name":"n`, `{"Item":{"a":"b"},"Name":"n"`,
		`{"Item":{"a":"b"]},"Name":"n"}`,
	} {
		_, _, err := decodeRawIn(body)
		require.NotNil(t, err, body)
		assert.Equal(t, "SerializationException", err.Code, body)
	}
}

// A member nested past the decoder's 10000 levels, counting the body's own
// object, is refused as decoding the whole body refuses it, and one at the
// limit is left as json: the null in its place does not hide its depth.
func Test_DecodeRawWithin_depthCountsFromTheBody(t *testing.T) {
	t.Parallel()

	const limit = 10000

	nested := func(levels int) string {
		return `{"Name":"n","Item":` + strings.Repeat(`{"a":`, levels) + `"b"` + strings.Repeat("}", levels) + "}"
	}

	require.True(t, jsontext.Value(nested(limit-1)).IsValid(), "the decoder reads a body at the limit")

	in, _, err := decodeRawIn(nested(limit - 1))
	require.Nil(t, err)
	assert.Len(t, in.ItemJS, (limit-1)*len(`{"a":}`)+len(`"b"`))

	arrays := `{"Item":{"a":` + strings.Repeat("[", limit-1) + strings.Repeat("]", limit-1) + "}}"

	for _, body := range []string{nested(limit), arrays} {
		_, _, err = decodeRawIn(body)
		require.NotNil(t, err)
		assert.Equal(t, "SerializationException", err.Code)

		assert.False(t, jsontext.Value(body).IsValid(), "the decoder refuses the body for its depth alone")
	}
}

// The member's json, where the body gives it once as an object, is found and
// not read: the decoder reads the rest of the body, and the caller the member,
// which DecodeMember answers as a body that does not decode when it is not
// valid json.
func Test_DecodeRawWithin_leavesTheMemberUnread(t *testing.T) {
	t.Parallel()

	for body, member := range map[string]string{
		"{\"Item\":{\"a\":\"\xff\"},\"Name\":\"n\"}":      "{\"a\":\"\xff\"}",
		`{"Name":"n","Item":{"a":tru}}`:                   `{"a":tru}`,
		"{\"Item\" :\n{\"a\":\"x\ny\"} , \"Name\":\"n\"}": "{\"a\":\"x\ny\"}",
		`{"Item":{"a":"\q"},"Name":"n"}`:                  `{"a":"\q"}`,
	} {
		in, _, err := decodeRawIn(body)
		require.Nil(t, err, body)
		assert.Equal(t, member, string(in.ItemJS), body)
		assert.Equal(t, "n", *in.Name, body)

		_, merr := awsjson.DecodeMember[map[string]string](in.ItemJS)
		require.NotNil(t, merr, body)
		assert.Equal(t, "SerializationException", merr.Code, body)
	}
}

// FuzzDecodeRawWithin: a body is read with its member left as json as
// decoding it whole reads it: the same input, the member's json decoding to
// the member, and a body that does not decode is refused, by the reader or,
// for a member's json the reader left unread, by DecodeMember.
func FuzzDecodeRawWithin(f *testing.F) {
	for _, seed := range []string{
		`{"Name":"n","Item":{"a":"b"},"Other":{"k":"v"},"Count":3}`, ` { "Item" : { "a" : "b" } } `,
		`{"Item":{"a":"b"},"Item":{"c":"d"}}`, `{"Item":null}`, `{"Item":[1]}`, `{"Item":{"a":"b"},"Count":"7"}`,
		strings.ReplaceAll(`{"It~u0065m":{"a":"b"}}`, "~", `\`),
		strings.ReplaceAll(`{"Item":{"a":"b"},"It~u0065m":{"a":"c"}}`, "~", `\`), `{"Name":"\"Item\":{","Item":{}}`,
		`{"Item":{"a":"b\"}"},"Name":"x"}`, `{"Item":{"a":"b"}}x`, `{"Item":{"a":"b"},}`, `{"Item":{"a":`, `[]`,
		"{\"Item\":{\"a\":\"\xff\"}}", `{"Item":{"a":"\q"}}`, `{"Count":1e3,"Item":{"a":"b"}}`, `{"Count":tru,"Item":{}}`,
		// Long text, to reach the search for the closing quote, with an
		// escaped quote and runs of backslashes before a quote.
		`{"Name":"abcdefghijklmnopqrstuvwxyz0123456789\"},\"Item\":{\"x\":\"y\"}","Item":{"a":"b"}}`,
		`{"Item":{"a":"abcdefghijklmnopqrstuvwxyz0123456789\\\\","b":"c"},"Name":"\\\"\\"}`,
		`{"Item":{"a":"\\\"abcdefghijklmnopqrstuvwxyz0123456789\\"},"Name":"éè \\\\\" x"}`,
		strings.ReplaceAll(`{"Item":{"a":"~u65e5~u672c~u8a9e~ud83d~ude00 ~u65e5~u672c~u8a9e"},"Name":"n"}`, "~", `\`),
		`{"Item":{"a":"abcdefghijklmnopqrstuvwxyz0123456789\u`, `{"Name":"abcdefghijklmnopqrstuvwxyz0123456789\\`,
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, body string) {
		want, werr := awsjson.Decode[rawIn]([]byte(body))

		got, _, gerr := decodeRawIn(body)

		if gerr == nil && got.ItemJS != nil {
			item, merr := awsjson.DecodeMember[map[string]string](got.ItemJS)
			if merr != nil {
				gerr = merr
			} else {
				got.Item, got.ItemJS = item, nil
			}
		}

		if werr != nil {
			require.NotNil(t, gerr, "%q", body)
			assert.Equal(t, werr.Code, gerr.Code)

			return
		}

		require.Nil(t, gerr, "%q", body)
		assert.Equal(t, want, got, "%q", body)
	})
}

func Test_DecodeRawWithin_emptyBody(t *testing.T) {
	t.Parallel()

	in, lenient, err := decodeRawIn("  ")
	require.Nil(t, err)
	assert.False(t, lenient)
	assert.Nil(t, in.ItemJS)
}

func Test_DecodeRawWithin_duplicateNames(t *testing.T) {
	t.Parallel()

	in, _, err := decodeRawIn(`{"Item":{"a":"b","a":"c"}}`)
	require.Nil(t, err)
	assert.JSONEq(t, `{"a":"c"}`, string(in.ItemJS))
}
