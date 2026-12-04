package ses

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/mail"
	"strings"
)

// parseAddress is the address part of an address that may carry a display
// name, Python's email.utils.parseaddr as moto uses it: "Jane <jane@x.org>"
// gives "jane@x.org", and a string that is no address is returned trimmed.
func parseAddress(s string) string {
	a, err := mail.ParseAddress(s)
	if err == nil {
		return a.Address
	}

	if open := strings.LastIndexByte(s, '<'); open >= 0 {
		if end := strings.IndexByte(s[open:], '>'); end > 0 {
			return strings.TrimSpace(s[open+1 : open+end])
		}
	}

	return strings.TrimSpace(s)
}

// validAddress reports whether address has a local part and a domain, moto's
// is_valid_address, which refuses one without as "Missing domain". It reads
// the address with the strict parseaddr, as moto does.
func validAddress(address string) bool {
	parts := strings.Split(pyParseAddr(address).address, "@")

	return len(parts) == 2 && parts[1] != ""
}

// rawSource is the sender of a raw message that names none in the call:
// LocalStack's get_source_from_raw, the rest of the first line that holds
// "From:", trimmed, or "" for none.
func rawSource(raw string) string {
	for line := range strings.SplitSeq(raw, "\n") {
		if strings.Contains(line, "From:") {
			return strings.TrimSpace(strings.ReplaceAll(line, "From:", ""))
		}
	}

	return ""
}

// rawRecipients are the addresses of a raw message's To, CC and BCC headers,
// in that order, as moto adds them to a SendRawEmail's destinations: the first
// header of each name only, parsed together by the strict getaddresses, every
// pair with an empty address dropped, and each written by formataddr. A list
// the strict parse refuses, such as "a@b.c; d@e.f", gives no address.
func rawRecipients(raw string) []string {
	headers := messageHeaders(raw)

	var fields []string

	for _, name := range []string{"to", "cc", "bcc"} {
		if v, ok := headers.first(name); ok {
			fields = append(fields, v)
		}
	}

	if len(fields) == 0 {
		return nil
	}

	var out []string

	for _, pair := range getAddresses(fields) {
		if pair.address != "" {
			out = append(out, formatAddress(pair.name, pair.address))
		}
	}

	return out
}

// header is one header of a message, its value unfolded as Python's compat32
// policy keeps it: the continuation lines' breaks stay.
type header struct {
	name, value string
}

type headerList []header

// first is the value of the first header named name, whatever its case.
func (h headerList) first(name string) (string, bool) {
	for _, hd := range h {
		if strings.EqualFold(hd.name, name) {
			return hd.value, true
		}
	}

	return "", false
}

// messageHeaders reads the headers of raw as email.message_from_string does:
// up to the first line that is neither a header nor a continuation, a leading
// continuation and a line with no name dropped, and a "From " line kept out
// (the envelope line first, the start of the body last, dropped elsewhere).
func messageHeaders(raw string) headerList {
	var lines []string

	for rest := raw; rest != ""; {
		line := rest[:lineEnd(rest)]
		rest = rest[len(line):]

		if !isHeaderLine(line) {
			break
		}

		lines = append(lines, line)
	}

	var (
		out  headerList
		name string
		vals []string
	)

	flush := func() {
		if name != "" {
			_, value, _ := strings.Cut(vals[0], ":")
			value = strings.TrimLeft(value, " \t") + strings.Join(vals[1:], "")
			out = append(out, header{name: name, value: strings.TrimRight(value, "\r\n")})
		}

		name, vals = "", nil
	}

	for i, line := range lines {
		if line[0] == ' ' || line[0] == '\t' {
			if name != "" {
				vals = append(vals, line)
			}

			continue
		}

		flush()

		if strings.HasPrefix(line, "From ") {
			if i > 0 && i == len(lines)-1 {
				break
			}

			continue
		}

		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}

		name, vals = line[:colon], []string{line}
	}

	flush()

	return out
}

// lineEnd is the length of the first line of s with its \r\n, \r or \n.
func lineEnd(s string) int {
	i := strings.IndexAny(s, "\r\n")

	switch {
	case i < 0:
		return len(s)
	case s[i] == '\r' && i+1 < len(s) && s[i+1] == '\n':
		return i + len("\r\n")
	default:
		return i + 1
	}
}

// isHeaderLine is feedparser's headerRE: a "From " line, a name of printable
// ASCII without ':' then ':', or a continuation.
func isHeaderLine(line string) bool {
	if strings.HasPrefix(line, "From ") || line[0] == ' ' || line[0] == '\t' {
		return true
	}

	for i := range len(line) {
		switch c := line[i]; {
		case c == ':':
			return true
		case c < '!' || c > '~':
			return false
		}
	}

	return false
}

// qpHeaderSafe are the bytes a Q encoded word writes as they are.
const qpHeaderSafe = "-!*+/abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// encodedWord is email.charset.Charset("utf-8").header_encode: name as one
// encoded word, base64 when that is shorter than Q, Q otherwise.
func encodedWord(name string) string {
	const groupBytes, groupChars = 3, 4

	b64 := len(name) / groupBytes * groupChars
	if len(name)%groupBytes != 0 {
		b64 += groupChars
	}

	qp := 0
	for i := range len(name) {
		qp += qpLen(name[i])
	}

	if b64 < qp {
		return "=?utf-8?b?" + base64.StdEncoding.EncodeToString([]byte(name)) + "?="
	}

	var b strings.Builder

	for i := range len(name) {
		switch c := name[i]; {
		case c == ' ':
			b.WriteByte('_')
		case strings.IndexByte(qpHeaderSafe, c) >= 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "=%02X", c)
		}
	}

	return "=?utf-8?q?" + b.String() + "?="
}

// qpLen is how many characters a Q encoded word writes for c.
func qpLen(c byte) int {
	if c == ' ' || strings.IndexByte(qpHeaderSafe, c) >= 0 {
		return 1
	}

	return len("=XX")
}

// messageIDGroups are the lengths of the groups of a message id.
var messageIDGroups = [...]int{16, 8, 4, 4, 4, 12, 6}

// messageID is a new SES message id, moto's get_random_message_id: seven
// groups of lowercase hex, 16-8-4-4-4-12-6 digits long.
func messageID() string {
	var raw [27]byte

	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(raw[:])

	digits := hex.EncodeToString(raw[:])

	var b strings.Builder

	b.Grow(len(digits) + len(messageIDGroups) - 1)

	at := 0
	for i, n := range messageIDGroups {
		if i > 0 {
			b.WriteByte('-')
		}

		b.WriteString(digits[at : at+n])
		at += n
	}

	return b.String()
}

// The bits of a version 4, RFC 4122 variant UUID.
const (
	uuidVersionKeep = 0x0f
	uuidVersion4    = 0x40
	uuidVariantKeep = 0x3f
	uuidVariant     = 0x80
)

// newUUID is a random version 4 UUID, Python's uuid4 as LocalStack's long_uid
// writes it.
func newUUID() string {
	var id [16]byte

	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(id[:])

	id[6] = id[6]&uuidVersionKeep | uuidVersion4
	id[8] = id[8]&uuidVariantKeep | uuidVariant

	h := hex.EncodeToString(id[:])

	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
