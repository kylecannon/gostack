package eventstream_test

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/protocol/eventstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_Append_KnownAnswer holds the encoder, and the decoder, to messages
// whose bytes and CRCs were computed apart from this package: the empty
// message of the aws-c-event-stream test vectors
// (encoded/positive/empty_message), and PAYLOAD_ONE_STR_HEADER and
// ERROR_EVENT_MESSAGE of botocore 1.42.59's tests/unit/test_eventstream.py,
// the two of its vectors whose headers are all strings.
func Test_Append_KnownAnswer(t *testing.T) {
	tests := []struct {
		name string
		give eventstream.Message
		want string
	}{
		{name: "empty message", want: "000000100000000005c248eb7d98c8ff"},
		{
			name: "one string header",
			give: eventstream.Message{
				Headers: []eventstream.Header{{Name: "content-type", Value: "application/json"}},
				Payload: []byte(`{'foo':'bar'}`),
			},
			want: "0000003d0000002007fd8396" +
				hex.EncodeToString([]byte("\x0ccontent-type\x07\x00\x10application/json{'foo':'bar'}")) + "8d9c08b1",
		},
		{
			name: "error event",
			give: eventstream.Message{Headers: []eventstream.Header{
				{Name: ":message-type", Value: "error"},
				{Name: ":error-code", Value: "code"},
				{Name: ":error-message", Value: "message"},
			}},
			want: "0000005200000042bf23637e" + hex.EncodeToString([]byte(
				"\x0d:message-type\x07\x00\x05error\x0b:error-code\x07\x00\x04code\x0e:error-message\x07\x00\x07message",
			)) + "6b6cea3d",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := eventstream.Append(nil, tt.give)
			require.NoError(t, err)
			assert.Equal(t, tt.want, hex.EncodeToString(got))

			want, err := hex.DecodeString(tt.want)
			require.NoError(t, err)

			decoded, err := eventstream.Decode(bytes.NewReader(want))
			require.NoError(t, err)
			require.Len(t, decoded, 1)
			assert.Equal(t, tt.give.Headers, decoded[0].Headers)
			assert.True(t, bytes.Equal(tt.give.Payload, decoded[0].Payload))
		})
	}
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
			name: "largest payload", giveType: "PayloadChunk", giveContent: "application/octet-stream",
			givePayload: bytes.Repeat([]byte("x"), eventstream.MaxPayload),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream, err := eventstream.AppendEvent(nil, tt.giveType, tt.giveContent, tt.givePayload)
			require.NoError(t, err)
			stream, err = eventstream.AppendEvent(stream, "Second", "text/plain", []byte("2"))
			require.NoError(t, err)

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

// Test_Append_RefusesTooLarge: a message a client would refuse, or the format
// cannot say, is an error and leaves dst as it was.
func Test_Append_RefusesTooLarge(t *testing.T) {
	tests := []struct {
		name string
		give eventstream.Message
	}{
		{name: "payload", give: eventstream.Message{Payload: make([]byte, eventstream.MaxPayload+1)}},
		{name: "header name", give: eventstream.Message{Headers: []eventstream.Header{{Name: strings.Repeat("n", 256)}}}},
		{
			name: "header value",
			give: eventstream.Message{Headers: []eventstream.Header{{Name: "n", Value: strings.Repeat("v", 32768)}}},
		},
		{
			name: "headers",
			give: eventstream.Message{Headers: func() []eventstream.Header {
				h := make([]eventstream.Header, 5)
				for i := range h {
					h[i] = eventstream.Header{Name: "n", Value: strings.Repeat("v", 30000)}
				}

				return h
			}()},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dst := []byte("kept")

			got, err := eventstream.Append(dst, tt.give)
			require.ErrorIs(t, err, eventstream.ErrTooLarge)
			assert.Equal(t, []byte("kept"), got)
		})
	}
}

func Test_Decode_RefusesCorruption(t *testing.T) {
	good, err := eventstream.AppendEvent(nil, "PayloadChunk", "application/octet-stream", []byte("abc"))
	require.NoError(t, err)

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

// FuzzDecode: whatever Decode accepts, Append writes back to the same bytes.
// Its seed corpus is in testdata/fuzz/FuzzDecode.
func FuzzDecode(f *testing.F) {
	f.Fuzz(func(t *testing.T, b []byte) {
		msgs, err := eventstream.Decode(bytes.NewReader(b))
		if err != nil {
			return
		}

		var again []byte

		for _, m := range msgs {
			again, err = eventstream.Append(again, m)
			require.NoError(t, err, "Append takes what Decode accepts")
		}

		assert.True(t, bytes.Equal(b, again), "a decoded stream encodes back to its bytes")
	})
}
