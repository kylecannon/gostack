package ses

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kylecannon/gostack/internal/awserr"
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
		{name: "plain", give: "From: a@b.c\nTo: x@y.z\n\nbody", want: addrA},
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

// A kept message with text that is not valid UTF-8 is listed with each invalid
// byte as U+FFFD.
func Test_mailbox_invalidUTF8(t *testing.T) {
	t.Parallel()

	m := newMailbox()
	m.add("id", addrA, map[string]string{"Subject": "x\xffy"})

	assert.JSONEq(t, "{\"messages\":[{\"Subject\":\"x�y\"}]}", string(m.list(nil, "", "")))
}

// Addresses the tables below use more than once.
const (
	addrA = "a@b.c"
	addrD = "d@e.f"
)

// Test_rawRecipients holds what moto's send_raw_email adds for each header
// block, as Python 3.13.12 in the LocalStack image at the pinned commit
// answered it (email.message_from_string, the strict getaddresses, formataddr).
func Test_rawRecipients(t *testing.T) {
	t.Parallel()

	tests := []struct {
		give string
		want []string
	}{
		{"To: a@b.c, Bee <b@b.c>\nCc: c@b.c\nBcc: d@b.c", []string{addrA, "Bee <b@b.c>", "c@b.c", "d@b.c"}},
		{"From: a@b.c", nil},
		{"To: a@b.c; d@e.f", nil},
		{"To: a@b.c, d@e.f", []string{addrA, addrD}},
		{"To: a@b.c\nTo: second@x.y", []string{addrA}},
		{"To: =?utf-8?b?w6lsw6g=?= <x@y.z>", []string{"=?utf-8?b?w6lsw6g=?= <x@y.z>"}},
		{`To: "Smith, J" <j@s.c>, plain@x.y`, []string{`"Smith, J" <j@s.c>`, "plain@x.y"}},
		{"To: undisclosed-recipients:;", nil},
		{"To: Group: a@b.c, d@e.f;", []string{addrA, addrD}},
		{"To: a@b.c,,d@e.f", []string{addrA, addrD}},
		{"To: <a@b.c>\nCc: c@d.e\nBcc: f@g.h", []string{addrA, "c@d.e", "f@g.h"}},
		{"To: nodomain", []string{"nodomain"}},
		{"To: a@b.c (comment)", []string{"comment <a@b.c>"}},
		{"To: Ünï <u@x.y>", []string{"=?utf-8?b?w5xuw68=?= <u@x.y>"}},
		{"To: a@b.c d@e.f", nil},
		{"To: ", nil},
		{"To: a@", nil},
		{"To: @b.c", []string{"@b.c"}},
		{"To: a@b@c", nil},
		{"To: x <a@b.c", []string{"x <a@b.c>"}},
		{"TO: upper@x.y\ncc: low@x.y", []string{"upper@x.y", "low@x.y"}},
		{"To: a@b.c,\n d@e.f", []string{addrA, addrD}},
		{"To: Jöhnathan Smith <j@x.y>", []string{"=?utf-8?q?J=C3=B6hnathan_Smith?= <j@x.y>"}},
		{"From x@y Mon\nTo: a@b.c", []string{addrA}},
		{`To: "a\"b" <q@x.y>`, []string{`"a\"b" <q@x.y>`}},
		{"To: a(x)@b.c", []string{"x x <a@b.c>"}}, //nolint:dupword // Python repeats the comment
		{"To: a@[1.2.3.4]", nil},
		{"To: (unbalanced <a@b.c>", nil},
		{"Subject: s\n continued\nTo: a@b.c\nBody-line-without-colon\nCc: c@d.e", []string{addrA}},
		{"To: a@b.c\r\nCc: d@e.f\r\n", []string{addrA, addrD}},
		{"To: Mr. Smith <s@x.y>", []string{`"Mr. Smith" <s@x.y>`}},
		{"To: , a@b.c", []string{addrA}},
	}

	for _, tt := range tests {
		t.Run(tt.give, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, rawRecipients(tt.give+"\n\nbody"))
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

			left := maxRenderedBytes

			got, err := renderTemplate(tt.give, data, &left)
			if tt.wantErr {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// nestedIfs is depth #if blocks around "x", each true by the value a.
func nestedIfs(depth int) string {
	return strings.Repeat("{{#if a}}", depth) + "x" + strings.Repeat("{{/if}}", depth)
}

// Blocks nest at most maxRenderDepth deep, in a branch that is skipped too;
// one more answers InvalidRenderingParameter.
func Test_renderTemplate_depth(t *testing.T) {
	t.Parallel()

	data := map[string]any{"a": true}
	left := maxRenderedBytes

	got, err := renderTemplate(nestedIfs(maxRenderDepth), data, &left)
	require.NoError(t, err)
	assert.Equal(t, "x", got)

	for _, tmpl := range []string{nestedIfs(maxRenderDepth + 1), "{{#if b}}" + nestedIfs(maxRenderDepth) + "{{/if}}"} {
		left = maxRenderedBytes
		_, err = renderTemplate(tmpl, data, &left)

		var aerr *awserr.Error
		require.ErrorAs(t, err, &aerr)
		assert.Equal(t, "InvalidRenderingParameter", aerr.Code)
		assert.Equal(t, 400, aerr.StatusCode)
	}
}

// A render that writes nothing still reads at most maxRenderScan bytes of
// template: an #each of 1,000 items around a skipped branch of 200 KiB reads
// 200 MiB and is refused, and the same template over 10 items renders.
func Test_renderTemplate_scan(t *testing.T) {
	t.Parallel()

	tmpl := "{{#each l}}{{#if no}}" + strings.Repeat("t", 200<<10) + "{{/if}}{{/each}}"
	items := func(n int) map[string]any {
		l := make([]any, n)
		for i := range l {
			l[i] = map[string]any{}
		}

		return map[string]any{"l": l}
	}

	left := maxRenderedBytes
	got, err := renderTemplate(tmpl, items(10), &left)
	require.NoError(t, err)
	assert.Empty(t, got)

	_, err = renderTemplate(tmpl, items(1000), &left)

	var aerr *awserr.Error
	require.ErrorAs(t, err, &aerr)
	assert.Equal(t, "InvalidRenderingParameter", aerr.Code)
	assert.Contains(t, aerr.Message, "104857600")
}

// A message renders at most maxRenderedBytes across its subject, text and
// HTML; past it the render answers InvalidRenderingParameter.
func Test_renderMessage_size(t *testing.T) {
	t.Parallel()

	const (
		valueBytes = 1 << 10
		perItem    = 128
	)

	// data is a list whose items render exactly maxRenderedBytes of body: 80
	// items of 128 values of 1 KiB.
	value := strings.Repeat("v", valueBytes)
	body := "{{#each l}}" + strings.Repeat("{{v}}", perItem) + "{{/each}}"
	list := strings.Repeat(`{"v":"`+value+`"},`, maxRenderedBytes/(valueBytes*perItem))
	data := `{"l":[` + strings.TrimSuffix(list, ",") + `]}`

	_, err := renderMessage(&template{Text: body}, data, time.Now())
	require.NoError(t, err, "exactly the limit")

	// A subject of one byte is one byte over.
	_, err = renderMessage(&template{Subject: "s", Text: body}, data, time.Now())

	var aerr *awserr.Error
	require.ErrorAs(t, err, &aerr)
	assert.Equal(t, "InvalidRenderingParameter", aerr.Code)
	assert.Contains(t, aerr.Message, "10485760")
}

// Groups and comments nest by recursion, as in Python. Past maxAddrDepth the
// parse finds no address instead of growing the stack until the process dies,
// on both the raw recipients and a named address; at the limit it still
// parses.
func Test_addressDepthIsBounded(t *testing.T) {
	t.Parallel()

	deep := map[string]string{
		"groups":   strings.Repeat(":", 6<<20),
		"comments": strings.Repeat("(", 2<<20) + strings.Repeat(")", 2<<20),
	}

	for name, nest := range deep {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			assert.Empty(t, rawRecipients("To: "+nest+"\n\nb"))
			assert.False(t, validAddress(nest+"a@b.c"))
		})
	}

	inside := strings.Repeat("(", maxAddrDepth-1) + "c" + strings.Repeat(")", maxAddrDepth-1)
	assert.Equal(t, []string{"c <a@b.c>"}, rawRecipients("To: a@b.c "+inside))

	over := strings.Repeat("(", maxAddrDepth+1) + "c" + strings.Repeat(")", maxAddrDepth+1)
	assert.Empty(t, rawRecipients("To: a@b.c "+over))
}

// The raw parsers never panic; the source is one line, with every "From:"
// taken out as LocalStack takes it out, and no recipient is empty.
func FuzzRawMessage(f *testing.F) {
	f.Add("From: Ann <a@b.c>\nTo: x@y.z, Bee <b@y.z>\nCc: c@y.z\nBcc: d@y.z\nSubject: s\n\nbody")
	f.Add("To: \"Last, First\" <f@l.c>\r\n\r\n")
	f.Add("From:\n\n")
	f.Add("")
	f.Add("To: " + strings.Repeat(":", 2*maxAddrDepth) + "\n\nb")
	f.Add("To: " + strings.Repeat("(", 2*maxAddrDepth) + strings.Repeat(")", 2*maxAddrDepth) + "\n\nb")

	f.Fuzz(func(t *testing.T, raw string) {
		source := rawSource(raw)
		require.NotContains(t, source, "\n")
		require.NotContains(t, source, "From:")

		for _, address := range rawRecipients(raw) {
			require.NotEmpty(t, address)
		}
	})
}

// fuzzRenderBudget is the output budget of a fuzzed render: small, so that a
// list repeated by #each reaches it.
const fuzzRenderBudget = 4 << 10

// The renderer never panics or loops, writes no more than its budget, and a
// template with no tag renders as it is.
func FuzzRenderTemplate(f *testing.F) {
	f.Add("Hi {{name}} {{#each l}}[{{v}}]{{/each}}{{#if a}}y{{else}}n{{/if}}", `{"name":"x","l":[{"v":1}],"a":true}`)
	f.Add("{{/each}}tail", `{}`)
	f.Add("{{#if", `{"if":1}`)
	f.Add("plain", `null`)
	f.Add(nestedIfs(maxRenderDepth+1), `{"a":true}`)
	// Five items of 64 values of 16 bytes: 5 KiB, past the budget.
	f.Add("{{#each l}}"+strings.Repeat("{{v}}", 64)+"{{/each}}",
		`{"l":[`+strings.TrimSuffix(strings.Repeat(`{"v":"0123456789abcdef"},`, 5), ",")+`]}`)

	f.Fuzz(func(t *testing.T, tmpl, data string) {
		var values map[string]any
		if json.Unmarshal([]byte(data), &values) != nil {
			return
		}

		left := fuzzRenderBudget

		got, err := renderTemplate(tmpl, values, &left)
		require.LessOrEqual(t, len(got), fuzzRenderBudget)

		if err == nil && !strings.Contains(tmpl, tagOpen) && utf8.ValidString(tmpl) && len(tmpl) <= fuzzRenderBudget {
			require.Equal(t, tmpl, got)
		}
	})
}
