package ses

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// This file is Python 3.13's address parser as moto reaches it through
// email.utils: AddrlistClass from email/_parseaddr.py, and the strict
// getaddresses and parseaddr around it. It walks bytes where Python walks code
// points; every character it tests is ASCII, so the two agree.

const (
	addrSpecials = "()<>@,:;.\"[]"
	addrLWS      = " \t"
	addrFWS      = addrLWS + "\r\n"
	addrAtomEnds = addrSpecials + addrFWS
	// addrPhraseEnds is addrAtomEnds without '.', which a display name may hold.
	addrPhraseEnds = "()<>@,:;\"[]" + addrFWS
	// maxAddrDepth bounds how deep the parse recurses: each open group and
	// each delimited part (a comment, a quoted string, a domain literal)
	// counts one level, on one counter. Python recurses for groups and nested
	// comments and raises RecursionError near its limit of 1,000 frames; Go
	// would grow the stack until the process dies, so past this depth the
	// parse fails and finds no address.
	maxAddrDepth = 1000
)

// addrPair is a (realname, address) tuple.
type addrPair struct {
	name, address string
}

// addrList is AddrlistClass over one field.
type addrList struct {
	f        string
	pos      int
	comments []string
	// depth counts the groups and delimited parts open now; tooDeep is set
	// once a level past maxAddrDepth is asked for, and ends the parse.
	depth   int
	tooDeep bool
}

// enter opens one level of nesting, or ends the parse when that passes
// maxAddrDepth. The caller calls leave only when enter returned true.
func (p *addrList) enter() bool {
	if p.depth >= maxAddrDepth {
		p.tooDeep = true
		p.pos = len(p.f)

		return false
	}

	p.depth++

	return true
}

func (p *addrList) leave() { p.depth-- }

func oneOf(c byte, set string) bool { return strings.IndexByte(set, c) >= 0 }

func (p *addrList) more() bool { return p.pos < len(p.f) }

func (p *addrList) at() byte { return p.f[p.pos] }

// gotonext skips white space and line breaks, keeping comments, and returns
// the spaces and tabs it skipped.
func (p *addrList) gotonext() string {
	var ws []byte

	for p.more() {
		switch c := p.at(); {
		case oneOf(c, addrFWS):
			if c != '\r' && c != '\n' {
				ws = append(ws, c)
			}

			p.pos++
		case c == '(':
			p.comments = append(p.comments, p.getdelimited('(', ")\r", true))
		default:
			return string(ws)
		}
	}

	return string(ws)
}

// getaddrlist parses every address, an empty pair for each that does not
// parse.
func (p *addrList) getaddrlist() []addrPair {
	var out []addrPair

	for p.more() {
		ad := p.getaddress()
		if len(ad) == 0 {
			ad = []addrPair{{}}
		}

		out = append(out, ad...)
	}

	return out
}

// getaddress parses the next address, or a group's addresses.
func (p *addrList) getaddress() []addrPair {
	p.comments = nil
	p.gotonext()

	start := p.pos
	plist := p.getphraselist()

	p.gotonext()

	var out []addrPair

	switch {
	case !p.more():
		if len(plist) > 0 {
			out = []addrPair{{strings.Join(p.comments, " "), plist[0]}}
		}
	case oneOf(p.at(), ".@"):
		// Python restores the comment list too, but it is the same list the
		// phrase appended to, so only the position goes back.
		p.pos = start
		spec := p.getaddrspec()
		out = []addrPair{{strings.Join(p.comments, " "), spec}}
	case p.at() == ':':
		p.pos++
		out = p.group()
	case p.at() == '<':
		route := p.getrouteaddr()

		name := strings.Join(plist, " ")
		if len(p.comments) > 0 {
			name += " (" + strings.Join(p.comments, " ") + ")"
		}

		out = []addrPair{{name, route}}
	case len(plist) > 0:
		out = []addrPair{{strings.Join(p.comments, " "), plist[0]}}
	case oneOf(p.at(), addrSpecials):
		p.pos++
	default:
		// No address here, and nothing to step over: Python returns none.
	}

	p.gotonext()

	if p.more() && p.at() == ',' {
		p.pos++
	}

	return out
}

// group parses the addresses of a group up to its ';'.
func (p *addrList) group() []addrPair {
	if !p.enter() {
		return nil
	}
	defer p.leave()

	var out []addrPair

	for p.more() {
		p.gotonext()

		if p.more() && p.at() == ';' {
			p.pos++

			break
		}

		out = append(out, p.getaddress()...)
	}

	return out
}

// getrouteaddr parses a route address, skipping the route, and returns its
// addr-spec.
func (p *addrList) getrouteaddr() string {
	if p.at() != '<' {
		return ""
	}

	route := false
	p.pos++
	p.gotonext()

	for p.more() {
		switch {
		case route:
			p.getdomain()

			route = false
		case p.at() == '>':
			p.pos++

			return ""
		case p.at() == '@':
			p.pos++
			route = true
		case p.at() == ':':
			p.pos++
		default:
			spec := p.getaddrspec()
			p.pos++

			return spec
		}

		p.gotonext()
	}

	return ""
}

// getaddrspec parses an addr-spec, "" when its domain does not parse.
func (p *addrList) getaddrspec() string {
	var parts []string

	p.gotonext()

	popBlank := func() {
		if len(parts) > 0 && pyStrip(parts[len(parts)-1]) == "" {
			parts = parts[:len(parts)-1]
		}
	}

local:
	for p.more() {
		keep := true

		switch c := p.at(); {
		case c == '.':
			popBlank()

			parts = append(parts, ".")
			p.pos++
			keep = false
		case c == '"':
			parts = append(parts, `"`+pyQuote(p.getdelimited('"', "\"\r", false))+`"`)
		case oneOf(c, addrAtomEnds):
			popBlank()

			break local
		default:
			parts = append(parts, p.getatom(addrAtomEnds))
		}

		if ws := p.gotonext(); keep && ws != "" {
			parts = append(parts, ws)
		}
	}

	if !p.more() || p.at() != '@' {
		return strings.Join(parts, "")
	}

	p.pos++
	p.gotonext()

	domain := p.getdomain()
	if domain == "" {
		return ""
	}

	return strings.Join(parts, "") + "@" + domain
}

// getdomain parses a domain, "" when it holds a second '@'.
func (p *addrList) getdomain() string {
	var b strings.Builder

	for p.more() {
		switch c := p.at(); {
		case oneOf(c, addrLWS):
			p.pos++
		case c == '(':
			p.comments = append(p.comments, p.getdelimited('(', ")\r", true))
		case c == '[':
			b.WriteString("[" + p.getdelimited('[', "]\r", false) + "]")
		case c == '.':
			p.pos++

			b.WriteByte('.')
		case c == '@':
			return ""
		case oneOf(c, addrAtomEnds):
			return b.String()
		default:
			b.WriteString(p.getatom(addrAtomEnds))
		}
	}

	return b.String()
}

// getdelimited reads from begin up to one of ends, unquoting backslashes, and
// with comments read as their text when comments is set.
func (p *addrList) getdelimited(begin byte, ends string, comments bool) string {
	if p.at() != begin {
		return ""
	}

	if !p.enter() {
		return ""
	}
	defer p.leave()

	var b strings.Builder

	quoted := false
	p.pos++

	for p.more() {
		c := p.at()

		switch {
		case quoted:
			b.WriteByte(c)

			quoted = false
		case oneOf(c, ends):
			p.pos++

			return b.String()
		case comments && c == '(':
			b.WriteString(p.getdelimited('(', ")\r", true))

			continue
		case c == '\\':
			quoted = true
		default:
			b.WriteByte(c)
		}

		p.pos++
	}

	return b.String()
}

// getatom reads up to one of ends.
func (p *addrList) getatom(ends string) string {
	start := p.pos

	for p.more() && !oneOf(p.at(), ends) {
		p.pos++
	}

	return p.f[start:p.pos]
}

// getphraselist reads the words of a display name.
func (p *addrList) getphraselist() []string {
	var words []string

	for p.more() {
		switch c := p.at(); {
		case oneOf(c, addrFWS):
			p.pos++
		case c == '"':
			words = append(words, p.getdelimited('"', "\"\r", false))
		case c == '(':
			p.comments = append(p.comments, p.getdelimited('(', ")\r", true))
		case oneOf(c, addrPhraseEnds):
			return words
		default:
			words = append(words, p.getatom(addrPhraseEnds))
		}
	}

	return words
}

// parseAddressList is _AddressList(field).addresslist.
func parseAddressList(field string) []addrPair {
	if field == "" {
		return nil
	}

	p := addrList{f: field}

	got := p.getaddrlist()
	if p.tooDeep {
		return nil
	}

	return got
}

// getAddresses is the strict email.utils.getaddresses: one empty pair in place
// of the whole list when the parse finds a different number of addresses than
// the fields' commas promise, or a parenthesis does not balance.
func getAddresses(fields []string) []addrPair {
	checked := make([]string, len(fields))
	want := 0

	for i, v := range fields {
		if !balancedParens(v) {
			v = "('', '')"
		}

		checked[i] = v
		want += 1 + strings.Count(stripQuotedNames(v), ",")
	}

	got := postParse(parseAddressList(strings.Join(checked, ", ")))
	if len(got) != want {
		return []addrPair{{}}
	}

	return got
}

// pyParseAddr is the strict email.utils.parseaddr: the one address of s, or
// an empty pair when s holds none or more than one.
func pyParseAddr(s string) addrPair {
	if !balancedParens(s) {
		s = "('', '')"
	}

	got := postParse(parseAddressList(s))
	if len(got) != 1 {
		return addrPair{}
	}

	return got[0]
}

// postParse empties a pair whose address holds '[', a domain literal the
// parser could not close.
func postParse(pairs []addrPair) []addrPair {
	for i, pair := range pairs {
		if strings.Contains(pair.address, "[") {
			pairs[i] = addrPair{}
		}
	}

	return pairs
}

// stripQuotedNames is _strip_quoted_realnames: s without its quoted strings.
func stripQuotedNames(s string) string {
	if !strings.Contains(s, `"`) {
		return s
	}

	var b strings.Builder

	start, open := 0, -1

	escaped := false
	for pos := range len(s) {
		switch c := s[pos]; {
		case escaped:
			escaped = false
		case c == '\\':
			escaped = true
		case c == '"' && open < 0:
			open = pos
		case c == '"':
			if start != open {
				b.WriteString(s[start:open])
			}

			start, open = pos+1, -1
		default:
			// Any other byte is kept as it is.
		}
	}

	if start < len(s) {
		b.WriteString(s[start:])
	}

	return b.String()
}

// balancedParens is _check_parenthesis: outside quoted strings and escapes,
// every '(' closes and no ')' comes first.
func balancedParens(s string) bool {
	s = stripQuotedNames(s)
	opens := 0

	escaped := false
	for pos := range len(s) {
		switch c := s[pos]; {
		case escaped:
			escaped = false
		case c == '\\':
			escaped = true
		case c == '(':
			opens++
		case c == ')':
			opens--
			if opens < 0 {
				return false
			}
		default:
			// Any other byte leaves the count as it is.
		}
	}

	return opens == 0
}

// pyQuote is _parseaddr.quote: backslash and double quote escaped.
func pyQuote(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s)
}

// pyStrip is Python's str.strip(), which also takes U+001C to U+001F as
// white space.
func pyStrip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
	})
}

// formatAddress is Python's email.utils.formataddr: the bare address when
// there is no name; a name of ASCII with its backslashes and quotes escaped,
// quoted when it holds a special character; any other name as one encoded
// word of UTF-8, the shorter of base64 and Q.
func formatAddress(name, address string) string {
	if name == "" {
		return address
	}

	if !isASCII(name) {
		return encodedWord(name) + " <" + address + ">"
	}

	quotes := ""
	if strings.ContainsAny(name, `[]\()<>@,:;".`) {
		quotes = `"`
	}

	return quotes + pyQuote(name) + quotes + " <" + address + ">"
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}

	return true
}
