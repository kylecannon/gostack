package value_test

import (
	"encoding/json/jsontext"
	"strings"
	"testing"

	api "github.com/kylecannon/gostack/internal/api/dynamodb"
	"github.com/kylecannon/gostack/internal/protocol/awsjson"
	"github.com/kylecannon/gostack/internal/service/dynamodb/value"
	"github.com/stretchr/testify/require"
)

// spaced writes json with white space after every token outside a string, as
// a client that does not compact its json (Python's json.dumps) writes it.
func spaced(text string) string {
	var b strings.Builder

	inString := false

	for i := 0; i < len(text); i++ {
		c := text[i]
		b.WriteByte(c)

		switch {
		case inString && c == '\\':
			i++
			b.WriteByte(text[i])
		case c == '"':
			inString = !inString
		case !inString && (c == ',' || c == ':'):
			b.WriteString(" ")
		case !inString && (c == '{' || c == '['):
			b.WriteString(" \n\t")
		default:
		}
	}

	return b.String()
}

// Test_JSONPacker_PackRequest_packsAsPack: PackRequest packs the json Pack
// wrote, with white space or without, as JSONPacker.Pack does, and the Packed
// shares no byte of its input.
func Test_JSONPacker_PackRequest_packsAsPack(t *testing.T) {
	t.Parallel()

	var k value.JSONPacker

	for _, item := range randomItems(500) {
		want, err := value.Pack(item)
		require.NoError(t, err)

		for _, text := range []string{want.JSON(), spaced(want.JSON()), " " + want.JSON() + "\r\n"} {
			raw := []byte(text)

			got, ok := k.PackRequest(raw)
			require.True(t, ok, "refused %s", text)
			require.Equal(t, string(want), string(got), text)
			require.True(t, value.EqualItems(item, value.Unpack(got)), text)

			for i := range raw {
				raw[i] = 0
			}

			require.Equal(t, string(want), string(got))
		}
	}

	_, ok := k.PackRequest(nil)
	require.False(t, ok)
}

// Test_JSONPacker_PackRequest_leavesTheRest: json a request may hold that
// PackRequest does not pack, because a decoded request would not give the item
// it reads, is left to the typed path, with the json JSONPacker leaves.
func Test_JSONPacker_PackRequest_leavesTheRest(t *testing.T) {
	t.Parallel()

	var k value.JSONPacker

	for _, text := range []string{
		`{"a":{"S":"x"},"a":{"S":"y"}}`, `{"a":{"M":{"b":{"S":"x"},"b":{"S":"y"}}}}`,
		`{"a":{"S":"x"},"b":{"S":"x"},"a":{"N":"1"}}`,
		`{"` + `\` + `u0061":{"S":"x"}}`, `{"a":{"S":"` + `\` + `u0078"}}`, `{"":{"S":"x"}}`,
		// A non-ASCII rune escaped as boto3 escapes it, after an escape the
		// encoder writes, in a value and in a name.
		`{"a":{"S":"x\n` + `\` + `u00e9y"}}`, `{"a\t` + `\` + `u4e2db":{"S":"x"}}`,
		`{"a":{}}`, `{"a":{"S":"x","N":"1"}}`, `{"a":{"N":"01"}}`, `{"a":{"B":"AQ"}}`,
		`{"a":{"SS":["x","x"]}}`, `{"a":{"SS":[]}}`, `{"a":{"S":"x"}`, `{"a":{"S":"x"}} x`, `[]`, `null`, ` `,
		"{\"a\":{\"S\":\"\xff\"}}",
	} {
		_, ok := k.PackRequest([]byte(text))
		require.False(t, ok, "%q", text)
	}

	// The same name in two maps is no repeat.
	_, ok := k.PackRequest([]byte(`{"a":{"M":{"a":{"S":"x"}}},"b":{"M":{"a":{"S":"x"}}}}`))
	require.True(t, ok)
}

// FuzzPackRequest: whatever json PackRequest takes, it takes as the decoded
// request reads it: the item the typed path decodes, the same item.
func FuzzPackRequest(f *testing.F) {
	for _, item := range packerItems() {
		p, err := value.Pack(item)
		if err != nil {
			f.Fatal(err)
		}

		f.Add([]byte(p.JSON()))
		f.Add([]byte(spaced(p.JSON())))
	}

	f.Add([]byte(`{"a":{"S":"x"},"a":{"S":"y"}}`))
	f.Add([]byte(`{"a":{"S":"x"},"b":{"M":{"c":{"S":"1"},"c":{"S":"2"}}}}`))

	f.Fuzz(func(t *testing.T, raw []byte) {
		// The request's reader has checked the json is valid, as it does
		// before it leaves an item as json.
		if !jsontext.Value(raw).IsValid(jsontext.AllowDuplicateNames(true)) {
			return
		}

		var k value.JSONPacker

		got, ok := k.PackRequest(raw)
		if !ok {
			return
		}

		var typed map[string]api.AttributeValue

		require.NoError(t, awsjson.Unmarshal(raw, &typed), string(raw))
		require.NoError(t, value.ValidateItem(typed), string(raw))

		want, err := value.Pack(typed)
		require.NoError(t, err)
		require.Equal(t, header(want), header(got), string(raw))
		require.True(t, value.EqualItems(typed, value.Unpack(got)), string(raw))
	})
}

// FuzzPackRequest_escapes: PackRequest takes a string exactly when it is
// quoted as the encoder quotes the text it decodes to, which is what lets two
// packed strings be compared by their json (value.SamePacked), and counts that
// text's length.
func FuzzPackRequest_escapes(f *testing.F) {
	for _, seed := range []string{
		`"x"`, `"\n\t\b\f\r"`, `"\u0001\u001f"`, `"\u001F"`, `"\u000a"`, `"A"`, `"\/"`,
		`"\"\\"`, `"é😀"`, `"é"`, `"😀"`, `"<>&"`, `" "`, "\" \"", `"\u007f"`,
		`"a\u0000b"`, `"\\u0001"`, `"ab\u00e9cd"`, `"\n\u4e2d\u6587"`, `"a\u0001\ud83d\ude00"`,
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, quoted string) {
		// One json string, with no white space around it.
		if !jsontext.Value(quoted).IsValid() || !strings.HasPrefix(quoted, `"`) || !strings.HasSuffix(quoted, `"`) {
			return
		}

		text, err := jsontext.AppendUnquote(nil, quoted)
		require.NoError(t, err)

		canonical := string(awsjson.AppendQuote(nil, string(text))) == quoted

		var k value.JSONPacker

		got, ok := k.PackRequest([]byte(`{"a":{"S":` + quoted + `}}`))
		require.Equal(t, canonical, ok, "%s", quoted)

		if ok {
			require.Equal(t, string(text), *value.Unpack(got)["a"].S)
			require.Equal(t, len("a")+len(text), got.Size())
		}
	})
}
