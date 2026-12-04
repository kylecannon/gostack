package awsjson_test

import (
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
	return awsjson.DecodeRawWithin([]byte(body), 1<<20, nil, splitItem)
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

	in, _, err := awsjson.DecodeRawWithin(body, 1<<20, nil, splitItem)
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
		`{"Item":{"a":`, `{"Item":{"a":"b"}} x`, "{\"Item\":{\"a\":\"\xff\"}}", `{"Item":{"a":"b"},}`, `[1]`,
	} {
		_, _, err := decodeRawIn(body)
		require.NotNil(t, err, body)
		assert.Equal(t, "SerializationException", err.Code, body)
	}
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
