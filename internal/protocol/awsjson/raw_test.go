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

func pickItem(in *rawIn) (*map[string]string, *[]byte) { return &in.Item, &in.ItemJS }

func decodeRawIn(body string) (*rawIn, bool, *awserr.Error) {
	return awsjson.DecodeRawWithin([]byte(body), 1<<20, nil, pickItem)
}

func Test_DecodeRawWithin_leavesTheMemberAsJSON(t *testing.T) {
	t.Parallel()

	in, lenient, err := decodeRawIn(` {"Name":"n", "Item" : {"a": {"S":"x"}} ,"Other":{"k":"v"},"Count":3}`)
	require.Nil(t, err)
	assert.False(t, lenient)
	assert.Nil(t, in.Item)
	assert.JSONEq(t, `{"a":{"S":"x"}}`, string(in.ItemJS))
	assert.Equal(t, map[string]string{"k": "v"}, in.Other, "another map of the type is decoded")
	assert.Equal(t, int32(3), in.Count)
}

func Test_DecodeRawWithin_nullAbsentAndRepeated(t *testing.T) {
	t.Parallel()

	for body, want := range map[string]string{
		`{"Item":null}`:                  "",
		`{}`:                             "",
		`{"Item":{"a":"b"},"Item":null}`: "",
		`{"Item":null,"Item":{"a":"b"}}`: `{"a":"b"}`,
		`{"Item":{"a":"b"},"Item":{}}`:   `{}`,
	} {
		in, _, err := decodeRawIn(body)
		require.Nil(t, err, body)
		assert.Equal(t, want, string(in.ItemJS), body)
	}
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
		`{"Item":{"a":`, `{"Item":{"a":"b"}} x`, "{\"Item\":{\"a\":\"\xff\"}}", `{"Item":{"a":"b"},}`,
	} {
		_, _, err := decodeRawIn(body)
		require.NotNil(t, err, body)
		assert.Equal(t, "SerializationException", err.Code, body)
	}
}

func Test_DecodeRawWithin_duplicateNames(t *testing.T) {
	t.Parallel()

	in, _, err := decodeRawIn(`{"Item":{"a":"b","a":"c"}}`)
	require.Nil(t, err)
	assert.JSONEq(t, `{"a":"c"}`, string(in.ItemJS))
}
