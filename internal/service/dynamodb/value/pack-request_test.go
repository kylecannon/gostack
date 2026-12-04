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

// Test_JSONPacker_PackRequest_quotesAgain: a string escaped another way than
// the encoder escapes its text, as boto3 escapes each non-ASCII rune, is
// packed as Pack packs the item it decodes to, its text quoted as the encoder
// quotes it, in a value, a name and a set's element. A snapshot holds no such
// string, and JSONPacker.Pack refuses it.
func Test_JSONPacker_PackRequest_quotesAgain(t *testing.T) {
	t.Parallel()

	var k value.JSONPacker

	for _, text := range escapedAll(
		`{"a":{"S":"caf~u00e9"}}`, `{"a":{"S":"~u65e5~u672C~u8a9e"}}`, `{"a":{"S":"~ud83d~ude00 ~uD83C~uDF89"}}`,
		`{"a":{"S":"~u0022~u005c~/~u000a~u000A~u001F~u0001~u0041"}}`, `{"a":{"S":"x~n~u00e9y~"~~~u0001"}}`,
		`{"~u00e9t~u00e9":{"S":"x"}}`, `{"a~t~u4e2db":{"S":"x"}}`, `{"~u0061":{"S":"x"}}`,
		`{"a":{"SS":["~u00e9","e","~u00e8"]}}`, `{"a":{"M":{"~u00e9":{"L":[{"S":"~u00e9"},{"SS":["~/"]}]}}}}`,
		`{ "a" : { "S" : "~u00e9" } }`,
	) {
		var typed map[string]api.AttributeValue

		require.NoError(t, awsjson.Unmarshal([]byte(text), &typed), text)

		want, err := value.Pack(typed)
		require.NoError(t, err)

		got, ok := k.PackRequest([]byte(text))
		require.True(t, ok, "refused %s", text)
		require.Equal(t, string(want), string(got), text)

		_, ok = k.Pack([]byte(text))
		require.False(t, ok, "a snapshot's string is as the encoder quotes it: %s", text)

		again, ok := k.Pack([]byte(got.JSON()))
		require.True(t, ok, text)
		require.Equal(t, got, again, text)
	}
}

// Test_JSONPacker_PackRequest_leavesTheRest: json a request may hold that
// PackRequest does not pack, because a decoded request would not give the item
// it reads, is left to the typed path, with the json JSONPacker leaves.
func Test_JSONPacker_PackRequest_leavesTheRest(t *testing.T) {
	t.Parallel()

	var k value.JSONPacker

	for _, text := range append(escapedAll(
		`{"a":{"S":"x"},"a":{"S":"y"}}`, `{"a":{"M":{"b":{"S":"x"},"b":{"S":"y"}}}}`,
		`{"a":{"S":"x"},"b":{"S":"x"},"a":{"N":"1"}}`, `{"":{"S":"x"}}`,
		// A name, or a set's element, written two ways is still one.
		`{"a":{"S":"x"},"~u0061":{"S":"y"}}`, `{"é":{"S":"x"},"~u00e9":{"S":"y"}}`,
		`{"a":{"SS":["é","~u00E9"]}}`, `{"a":{"SS":["~/","/"]}}`,
		`{"a":{}}`, `{"a":{"S":"x","N":"1"}}`, `{"a":{"N":"01"}}`, `{"a":{"B":"AQ"}}`,
		`{"a":{"SS":["x","x"]}}`, `{"a":{"SS":[]}}`, `{"a":{"S":"x"}`, `{"a":{"S":"x"}} x`, `[]`, `null`, ` `,
		// The reader leaves the item unread, so json that is not valid
		// comes here: an escape json does not have, and a surrogate not in a
		// pair.
		`{"a":{"S":"~x"}}`, `{"a":{"S":"~u12"}}`, `{"a":{"S":"~uzzzz"}}`, `{"a":{"S":"~u00g1"}}`,
		`{"a":{"S":"~ud800"}}`, `{"a":{"S":"~ud800x"}}`, `{"a":{"S":"~ude00~ud83d"}}`, `{"a":{"S":"~ud83d~u0041"}}`,
		`{"a":{"S":"x~`, `{"a":{"S":"x`, `{"a":{"S":"~ud83d~ude0`, `{"a":{"S":"~ud83d~`,
		// A number or binary escaped decodes, but the encoder writes none.
		`{"a":{"N":"~u0031"}}`, `{"a":{"B":"A~u0051=="}}`,
		// A type escaped is a name the decoder does not know.
		`{"a":{"~u0053":"x"}}`,
	),
		"{\"a\":{\"S\":\"\xff\"}}",
		// A byte below 0x20 in a string, which base64 would skip.
		"{\"a\":{\"S\":\"x\ny\"}}", "{\"a\nb\":{\"S\":\"x\"}}", "{\"a\":{\"B\":\"AQ\n==\"}}", "{\"a\":{\"N\":\"1\t\"}}",
	) {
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

	for _, seed := range escapedAll(
		`{"a":{"S":"x"},"a":{"S":"y"}}`, `{"a":{"S":"x"},"b":{"M":{"c":{"S":"1"},"c":{"S":"2"}}}}`,
		// Runes escaped as boto3 escapes them, a surrogate pair among them.
		`{"~u00e9":{"S":"~u65e5~u672c ~ud83d~ude00"},"b":{"SS":["~u00e9","~u00e8"]}}`,
		`{"a":{"S":"~u0022~u005c~/~u000A~u0001~u001F"},"~u0062":{"L":[{"S":"~uD83C~uDF89"}]}}`,
		`{"a":{"S":"~ud800"}}`, `{"a":{"S":"~ude00~ud83d"}}`, `{"a":{"S":"x`,
		`{"a":{"S":"é"},"~u00e9":{"S":"x"}}`,
	) {
		f.Add([]byte(seed))
	}

	f.Add([]byte("{\"a\":{\"S\":\"x\ny\"}}"))

	f.Fuzz(func(t *testing.T, raw []byte) {
		var k value.JSONPacker

		got, ok := k.PackRequest(raw)
		if !ok {
			return
		}

		// The request's reader leaves the item unread, so PackRequest is
		// what checks the json it takes is valid.
		require.True(t, jsontext.Value(raw).IsValid(), "%q", raw)

		var typed map[string]api.AttributeValue

		require.NoError(t, awsjson.Unmarshal(raw, &typed), string(raw))
		require.NoError(t, value.ValidateItem(typed), string(raw))

		want, err := value.Pack(typed)
		require.NoError(t, err)
		require.Equal(t, header(want), header(got), string(raw))
		require.True(t, value.EqualItems(typed, value.Unpack(got)), string(raw))

		// The json is as the encoder writes it, which a snapshot's packer
		// takes as it is: two packed items compare by their json.
		again, ok := k.Pack([]byte(got.JSON()))
		require.True(t, ok, string(raw))
		require.Equal(t, got, again, string(raw))
	})
}

// FuzzPackRequest_escapes: PackRequest takes every json string, however it
// is escaped, and packs it quoted as the encoder quotes the text it decodes
// to, which is what lets two packed strings be compared by their json
// (value.SamePacked), counting that text's length. A snapshot's packer takes
// a string exactly when it is quoted so already. What is not a json string
// PackRequest refuses.
func FuzzPackRequest_escapes(f *testing.F) {
	for _, seed := range escapedAll(
		`"x"`, `"~n~t~b~f~r"`, `"~u0001~u001f"`, `"~u001F"`, `"~u000a"`, `"A"`, `"~/"`,
		`"~"~~"`, `"é😀"`, `"é"`, `"😀"`, `"<>&"`, `" "`, `"~u007f"`,
		`"a~u0000b"`, `"~~u0001"`, `"ab~u00e9cd"`, `"~n~u4e2d~u6587"`, `"a~u0001~ud83d~ude00"`,
		`"~u00E9~u4E2D"`, `"~uD83D~uDE00"`, `"~ud83c~udf89x"`, `"~u0022~u005c~u005C~u0041"`, `"~u2028~u2029"`,
		`"~ud800"`, `"~udc00"`, `"~ud83d~u0041"`, `"~ude00~ud83d"`, `"~ud83d"`, `"~u00"`, `"~`, `"~ud83d~`,
	) {
		f.Add(seed)
	}

	f.Add("\" \"")
	f.Add("\"\x01\"")
	f.Add("\"\xff\"")

	f.Fuzz(func(t *testing.T, quoted string) {
		var k value.JSONPacker

		item := `{"a":{"S":` + quoted + `}}`
		got, ok := k.PackRequest([]byte(item))

		if !jsontext.Value(item).IsValid() {
			require.False(t, ok, "%q", quoted)

			return
		}

		// One json string, with no white space around it.
		if !jsontext.Value(quoted).IsValid() || !strings.HasPrefix(quoted, `"`) || !strings.HasSuffix(quoted, `"`) {
			return
		}

		require.True(t, ok, "%q", quoted)

		text, err := jsontext.AppendUnquote(nil, quoted)
		require.NoError(t, err)

		canonical := string(awsjson.AppendQuote(nil, string(text)))

		require.Equal(t, `{"a":{"S":`+canonical+`}}`, got.JSON(), "%q", quoted)
		require.Equal(t, string(text), *value.Unpack(got)["a"].S)
		require.Equal(t, len("a")+len(text), got.Size())

		_, ok = k.Pack([]byte(item))
		require.Equal(t, canonical == quoted, ok, "%q", quoted)
	})
}

// escapedAll writes each ~ of the texts as a backslash: json with escapes,
// \uXXXX among them, written so that no tool reading this file takes an
// escape of the json for one of Go.
func escapedAll(texts ...string) []string {
	out := make([]string, len(texts))
	for i, text := range texts {
		out[i] = strings.ReplaceAll(text, "~", `\`)
	}

	return out
}
