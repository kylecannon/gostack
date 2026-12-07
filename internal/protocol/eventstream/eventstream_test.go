package eventstream_test

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/kylecannon/gostack/internal/protocol/eventstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_Append_KnownAnswer holds the encoder to the empty message of the
// aws-c-event-stream test vectors (encoded/positive/empty_message), whose
// CRCs were computed apart from this package.
func Test_Append_KnownAnswer(t *testing.T) {
	got := eventstream.Append(nil, eventstream.Message{})

	assert.Equal(t, "000000100000000005c248eb7d98c8ff", hex.EncodeToString(got))
}

func Test_AppendEvent_RoundTrip(t *testing.T) {
	tests := []struct {
		name        string
		giveType    string
		giveContent string
		givePayload []byte
	}{
		{
			name: "payload chunk", giveType: "PayloadChunk", giveContent: "application/octet-stream",
			givePayload: []byte(`"hello"`),
		},
		{name: "empty payload", giveType: "InvokeComplete", giveContent: "application/json", givePayload: nil},
		{
			name: "large payload", giveType: "PayloadChunk", giveContent: "application/octet-stream",
			givePayload: bytes.Repeat([]byte("x"), 1<<20),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream := eventstream.AppendEvent(nil, tt.giveType, tt.giveContent, tt.givePayload)
			stream = eventstream.AppendEvent(stream, "Second", "text/plain", []byte("2"))

			got, err := eventstream.Decode(bytes.NewReader(stream))
			require.NoError(t, err)
			require.Len(t, got, 2)

			assert.Equal(t, tt.giveType, got[0].Header(":event-type"))
			assert.Equal(t, tt.giveContent, got[0].Header(":content-type"))
			assert.Equal(t, "event", got[0].Header(":message-type"))
			assert.Len(t, got[0].Payload, len(tt.givePayload))
			assert.True(t, bytes.Equal(tt.givePayload, got[0].Payload) || len(tt.givePayload) == 0)
			assert.Equal(t, "Second", got[1].Header(":event-type"))
			assert.Equal(t, []byte("2"), got[1].Payload)
		})
	}
}

func Test_Decode_RefusesCorruption(t *testing.T) {
	good := eventstream.AppendEvent(nil, "PayloadChunk", "application/octet-stream", []byte("abc"))

	tests := []struct {
		name string
		give func([]byte) []byte
	}{
		{name: "prelude crc", give: func(b []byte) []byte { b[9] ^= 1; return b }},
		{name: "payload byte", give: func(b []byte) []byte { b[len(b)-5] ^= 1; return b }},
		{name: "truncated", give: func(b []byte) []byte { return b[:len(b)-2] }},
		{name: "short prelude", give: func(b []byte) []byte { return b[:5] }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := eventstream.Decode(bytes.NewReader(tt.give(bytes.Clone(good))))
			require.ErrorIs(t, err, eventstream.ErrMalformed)
		})
	}
}

func FuzzDecode(f *testing.F) {
	f.Add(eventstream.AppendEvent(nil, "PayloadChunk", "application/octet-stream", []byte("abc")))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, b []byte) {
		msgs, err := eventstream.Decode(bytes.NewReader(b))
		if err != nil {
			return
		}

		var again []byte
		for _, m := range msgs {
			again = eventstream.Append(again, m)
		}

		assert.True(t, bytes.Equal(b, again), "a decoded stream encodes back to its bytes")
	})
}
