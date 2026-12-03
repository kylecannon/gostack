package ses

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_rawSource(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		give string
		want string
	}{
		{name: "plain", give: "From: a@b.c\nTo: x@y.z\n\nbody", want: "a@b.c"},
		{name: "named", give: "Subject: s\r\nFrom: Ann <a@b.c>\r\n\r\nbody", want: "Ann <a@b.c>"},
		{name: "none", give: "To: x@y.z\n\nbody", want: ""},
		// Any line counts, the body's too, as in LocalStack.
		{name: "in the body", give: "To: x@y.z\n\nReply-From: a@b.c", want: "Reply- a@b.c"},
		{name: "empty", give: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, rawSource(tt.give))
		})
	}
}

func Test_rawRecipients(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		give string
		want []string
	}{
		{
			name: "to cc bcc",
			give: "To: a@b.c, Bee <b@b.c>\nCc: c@b.c\nBcc: d@b.c\n\nbody",
			want: []string{"a@b.c", "Bee <b@b.c>", "c@b.c", "d@b.c"},
		},
		{name: "none", give: "From: a@b.c\n\nbody", want: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, rawRecipients(tt.give))
		})
	}
}

func Test_renderTemplate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		give    string
		data    string
		want    string
		wantErr bool
	}{
		{name: "value", give: "Hi {{name}}!", data: `{"name":"Ann"}`, want: "Hi Ann!"},
		{name: "number", give: "{{n}}", data: `{"n":3}`, want: "3"},
		{name: "each", give: "{{#each l}}<{{v}}>{{/each}}", data: `{"l":[{"v":1},{"v":"b"}]}`, want: "<1><b>"},
		{name: "if else", give: "{{#if a}}yes{{else}}no{{/if}}", data: `{"a":""}`, want: "no"},
		{name: "if true", give: "{{#if a}}yes{{else}}no{{/if}}", data: `{"a":[1]}`, want: "yes"},
		{name: "missing", give: "{{gone}}", data: `{}`, wantErr: true},
		{name: "unclosed tag", give: "a {{b", data: `{"b":"c"}`, want: "a c"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var data map[string]any
			require.NoError(t, json.Unmarshal([]byte(tt.data), &data))

			got, err := renderTemplate(tt.give, data)
			if tt.wantErr {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// The raw parsers never panic; the source is one line, with every "From:"
// taken out as LocalStack takes it out, and no recipient is empty.
func FuzzRawMessage(f *testing.F) {
	f.Add("From: Ann <a@b.c>\nTo: x@y.z, Bee <b@y.z>\nCc: c@y.z\nBcc: d@y.z\nSubject: s\n\nbody")
	f.Add("To: \"Last, First\" <f@l.c>\r\n\r\n")
	f.Add("From:\n\n")
	f.Add("")

	f.Fuzz(func(t *testing.T, raw string) {
		source := rawSource(raw)
		require.NotContains(t, source, "\n")
		require.NotContains(t, source, "From:")

		for _, address := range rawRecipients(raw) {
			require.NotEmpty(t, address)
		}
	})
}

// The renderer never panics or loops, and a template with no tag renders as
// it is.
func FuzzRenderTemplate(f *testing.F) {
	f.Add("Hi {{name}} {{#each l}}[{{v}}]{{/each}}{{#if a}}y{{else}}n{{/if}}", `{"name":"x","l":[{"v":1}],"a":true}`)
	f.Add("{{/each}}tail", `{}`)
	f.Add("{{#if", `{"if":1}`)
	f.Add("plain", `null`)

	f.Fuzz(func(t *testing.T, tmpl, data string) {
		var values map[string]any
		if json.Unmarshal([]byte(data), &values) != nil {
			return
		}

		got, err := renderTemplate(tmpl, values)
		if err == nil && !strings.Contains(tmpl, tagOpen) && utf8.ValidString(tmpl) {
			require.Equal(t, tmpl, got)
		}
	})
}
