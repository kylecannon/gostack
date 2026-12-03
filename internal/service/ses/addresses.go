package ses

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"net/mail"
	"net/textproto"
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
// is_valid_address, which refuses one without as "Missing domain".
func validAddress(address string) bool {
	parts := strings.Split(parseAddress(address), "@")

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
// in that order, as moto adds them to a SendRawEmail's destinations. A header
// that does not parse as an address list gives what parses of it by comma.
func rawRecipients(raw string) []string {
	header, err := textproto.NewReader(bufio.NewReader(strings.NewReader(raw))).ReadMIMEHeader()
	if err != nil && len(header) == 0 {
		return nil
	}

	var out []string

	for _, name := range []string{"To", "Cc", "Bcc"} {
		for _, value := range header.Values(name) {
			out = append(out, headerAddresses(value)...)
		}
	}

	return out
}

// headerAddresses are the addresses of one header value, formatted as
// Python's formataddr writes them.
func headerAddresses(value string) []string {
	var out []string

	list, err := mail.ParseAddressList(value)
	if err == nil {
		for _, a := range list {
			out = append(out, formatAddress(a.Name, a.Address))
		}

		return out
	}

	for part := range strings.SplitSeq(value, ",") {
		if address := parseAddress(part); address != "" {
			out = append(out, address)
		}
	}

	return out
}

// formatAddress is Python's email.utils.formataddr: the bare address when there
// is no name, the name quoted when it holds a special character.
func formatAddress(name, address string) string {
	if name == "" {
		return address
	}

	if strings.ContainsAny(name, `()<>@,:;."[]\`) {
		name = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(name) + `"`
	}

	return name + " <" + address + ">"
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
