package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func Test_markRaw(t *testing.T) {
	t.Parallel()

	g, err := encodedGenerator(t, protoJSON, "", "", serviceOptions{RawMembers: []string{"GetInput.Key"}})
	require.NoError(t, err)

	types, err := g.typesFile()
	require.NoError(t, err)
	require.Contains(t, types, "KeyJSON []byte `json:\"-\"`")

	read := g.ops["Get"].input
	require.NotNil(t, rawFieldOf(read))
	require.Equal(t, "KeyJSON", rawFieldOf(read).raw.goName)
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

	_, err := encodedGenerator(t, `["json","query"]`, "", "", serviceOptions{RawMembers: []string{"GetInput.Key"}})
	require.ErrorContains(t, err, "json as the only protocol")
}
