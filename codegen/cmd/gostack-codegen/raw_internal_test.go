package main

import (
	"testing"

	"github.com/kylecannon/gostack/codegen/spec"
	"github.com/stretchr/testify/require"
)

// rawKey is the raw member the tests name.
const rawKey = "GetInput.Key"

func Test_markRaw(t *testing.T) {
	t.Parallel()

	g, err := encodedGenerator(t, protoJSON, "", "", serviceOptions{RawMembers: []string{rawKey}})
	require.NoError(t, err)

	types, err := g.typesFile()
	require.NoError(t, err)
	require.Contains(t, types, "KeyJSON []byte `json:\"-\"`")

	read := g.ops["Get"].input
	require.NotNil(t, rawFieldOf(read))
	require.Equal(t, "KeyJSON", rawFieldOf(read).raw.goName)

	dispatch, err := g.dispatchFile()
	require.NoError(t, err)
	require.Contains(t, dispatch, "type getInputRaw struct {\n\tGetInput\n\n\tKey awsjson.RawMember `json:\"Key\"`\n}")
	require.Contains(t, dispatch, "return &w.GetInput, &w.Key, &w.GetInput.KeyJSON")

	codec, err := g.jsonFile()
	require.NoError(t, err)
	require.Contains(t, codec, "A call's own reader goes through decodeJSONRaw.")
}

func Test_markRaw_refuses(t *testing.T) {
	t.Parallel()

	for entry, want := range map[string]string{
		"GetInput":          "is not Input.Member",
		"GetOutput.Item":    "is no operation input",
		"Nothing.Key":       "is no operation input",
		"GetInput.Missing":  "not a map member",
		"GetInput.Unnamed.": "not a map member",
	} {
		_, err := encodedGenerator(t, protoJSON, "", "", serviceOptions{RawMembers: []string{entry}})
		require.ErrorContains(t, err, want, entry)
	}

	_, err := encodedGenerator(t, `["json","query"]`, "", "", serviceOptions{RawMembers: []string{rawKey}})
	require.ErrorContains(t, err, "json as the only protocol")

	_, err = encodedGenerator(t, protoJSON, "", "", serviceOptions{RawMembers: []string{rawKey, rawKey}})
	require.ErrorContains(t, err, "has a raw member already")

	// A check of the member, or of a struct inside it, would never see it.
	for _, key := range []string{"GetRequest.Key", "Value.S"} {
		svc, perr := spec.ParseBytes([]byte(checkedRawModel))
		require.NoError(t, perr)

		_, err = newModel("enc", serviceOptions{
			RawMembers: []string{rawKey},
			Validation: &validation{Checks: map[string]check{key: checkRequired}},
		}, svc, nil)
		require.ErrorContains(t, err, "a Validation check reaches it", key)
	}
}

// checkedRawModel is a json service whose input's map member, and the struct
// inside it, have a required trait to check.
const checkedRawModel = `{"metadata":{"protocol":"json","jsonVersion":"1.0","targetPrefix":"Enc",
	"apiVersion":"2020-01-01","endpointPrefix":"enc"},
	"operations":{"Get":{"name":"Get","http":{"method":"POST","requestUri":"/"},
		"input":{"shape":"GetRequest"}}},
	"shapes":{
		"String":{"type":"string"},
		"Value":{"type":"structure","required":["S"],"members":{"S":{"shape":"String"}}},
		"ItemMap":{"type":"map","key":{"shape":"String"},"value":{"shape":"Value"}},
		"GetRequest":{"type":"structure","required":["Key"],"members":{"Key":{"shape":"ItemMap"}}}}}`
