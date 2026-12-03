package ses

import (
	"crypto/rand"
	"encoding/json"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	api "github.com/kylecannon/gostack/internal/api/ses"
)

// The template language of SES as moto renders it, a subset of Handlebars:
// {{name}} is a value of the data, {{#each list}}...{{/each}} repeats its body
// for each object of a list, with that object as the data, and
// {{#if name}}...{{else}}...{{/if}} keeps one branch by whether the value is
// set and not empty.

const (
	tagOpen  = "{{"
	tagClose = "}}"

	tagEach    = "#each"
	tagEachEnd = "/each"
	tagIf      = "#if"
	tagIfEnd   = "/if"
	tagElse    = "else"
)

// renderer walks one template.
type renderer struct {
	s string
	i int
}

// renderTemplate renders s with data.
func renderTemplate(s string, data map[string]any) (string, error) {
	r := renderer{s: s}

	var b strings.Builder

	// A closing tag with nothing open ends the template, as in moto.
	_, err := r.block(&b, data)

	return b.String(), err
}

// block renders up to the next closing tag (/each, /if or else) or the end of
// the template, writing to b, or skipping what it reads when b is nil, and
// returns the closing tag it stopped at, "" at the end.
func (r *renderer) block(b *strings.Builder, data map[string]any) (string, error) {
	for r.i < len(r.s) {
		open := strings.Index(r.s[r.i:], tagOpen)
		if open < 0 {
			if b != nil {
				b.WriteString(r.s[r.i:])
			}

			r.i = len(r.s)

			break
		}

		if b != nil {
			b.WriteString(r.s[r.i : r.i+open])
		}

		r.i += open + len(tagOpen)
		tag := r.tag()

		switch {
		case tag == tagEachEnd, tag == tagIfEnd, tag == tagElse:
			return tag, nil
		case strings.HasPrefix(tag, tagEach):
			err := r.each(b, data, strings.TrimSpace(strings.TrimPrefix(tag, tagEach)))
			if err != nil {
				return "", err
			}
		case strings.HasPrefix(tag, tagIf):
			err := r.cond(b, data, strings.TrimSpace(strings.TrimPrefix(tag, tagIf)))
			if err != nil {
				return "", err
			}
		case b == nil:
		default:
			v, ok := data[tag]
			if !ok || v == nil {
				return "", api.NewMissingRenderingAttributeException("Attribute '" + tag +
					"' is not present in the rendering data.")
			}

			b.WriteString(valueText(v))
		}
	}

	return "", nil
}

// tag reads the text of a tag up to its "}}", trimmed, and moves past it. A
// tag with no "}}" runs to the end of the template.
func (r *renderer) tag() string {
	end := strings.Index(r.s[r.i:], tagClose)
	if end < 0 {
		tag := strings.TrimSpace(r.s[r.i:])
		r.i = len(r.s)

		return tag
	}

	tag := strings.TrimSpace(r.s[r.i : r.i+end])
	r.i += end + len(tagClose)

	return tag
}

// each renders the body of an #each once per object of the list name, or
// skips it when b is nil.
func (r *renderer) each(b *strings.Builder, data map[string]any, name string) error {
	items, _ := data[name].([]any)
	start := r.i

	if b == nil || len(items) == 0 {
		_, err := r.block(nil, data)

		return err
	}

	for _, item := range items {
		r.i = start

		object, _ := item.(map[string]any)

		_, err := r.block(b, object)
		if err != nil {
			return err
		}
	}

	return nil
}

// cond renders the branch of an #if that its value picks, or skips both when
// b is nil.
func (r *renderer) cond(b *strings.Builder, data map[string]any, name string) error {
	set := truthy(data[name])

	then, otherwise := b, (*strings.Builder)(nil)
	if !set {
		then, otherwise = nil, b
	}

	closer, err := r.block(then, data)
	if err != nil || closer != tagElse {
		return err
	}

	_, err = r.block(otherwise, data)

	return err
}

// truthy is Python's truth of a JSON value.
func truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}

	return true
}

// valueText is a value of the data as it appears in the message.
func valueText(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	}

	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}

	return string(raw)
}

// renderMessage renders a template's subject, text and HTML with the JSON
// object data and wraps them as moto does: a Date and a Subject line, then a
// multipart/alternative MIME message with a text and an HTML part.
func renderMessage(t *template, data string, now time.Time) (string, error) {
	var values map[string]any
	err := json.Unmarshal([]byte(data), &values)
	if err != nil {
		return "", api.NewInvalidRenderingParameterException("Template rendering data is invalid")
	}

	parts := [3]string{t.Subject, t.Text, t.HTML}
	for i, part := range parts {
		rendered, err := renderTemplate(part, values)
		if err != nil {
			return "", err
		}

		parts[i] = rendered
	}

	boundary := mimeBoundary()

	var b strings.Builder

	b.WriteString("Date: " + now.Format("2006-01-02T15:04:05.000000") + "\r\n")
	b.WriteString("Subject: " + parts[0] + "\r\n")
	b.WriteString("Content-Type: multipart/alternative; boundary=\"" + boundary + "\"\nMIME-Version: 1.0\n\n")

	for i, kind := range []string{"plain", "html"} {
		b.WriteString("--" + boundary + "\n")
		b.WriteString("Content-Type: text/" + kind + ";charset=UTF-8\nMIME-Version: 1.0\n")
		b.WriteString("Content-Transfer-Encoding: " + transferEncoding(parts[i+1]) + "\n\n")
		b.WriteString(parts[i+1] + "\n")
	}

	b.WriteString("--" + boundary + "--\n")

	return b.String(), nil
}

// transferEncoding is Python's encode_7or8bit: 7bit for ASCII, 8bit for the
// rest.
func transferEncoding(s string) string {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return "8bit"
		}
	}

	return "7bit"
}

// boundaryDigits is how many digits a boundary carries.
const boundaryDigits = 19

// mimeBoundary is a boundary in the form Python's email package makes:
// fifteen '=', nineteen digits, two '='.
func mimeBoundary() string {
	limit := new(big.Int).Exp(big.NewInt(10), big.NewInt(boundaryDigits), nil) //nolint:mnd // decimal

	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		n = big.NewInt(0)
	}

	digits := n.String()

	return "===============" + strings.Repeat("0", boundaryDigits-len(digits)) + digits + "=="
}
