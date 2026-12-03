package logs

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"regexp"
	"regexp/syntax"
	"strings"
)

// matcher decides whether an event's message matches a filter pattern.
type matcher func(message string) bool

// matchAll is the matcher of an empty pattern and of one outside the syntax
// compilePattern reads.
func matchAll(string) bool { return true }

// compilePattern returns the matcher of a FilterLogEvents filterPattern, as the
// CloudWatch Logs user guide ("Filter pattern syntax") describes it:
//
//   - empty or blank: every event;
//   - %regex%: events the regular expression finds a match in;
//   - terms, bare or "quoted": events that contain every term, case-sensitive.
//     A quoted term is taken as it is, so "-1" is the text -1, and a quoted
//     blank such as " " asks nothing. A term written %regex% is a regular
//     expression;
//   - -term: events that contain none of the - terms;
//   - ?term: events that contain at least one of the ? terms. When the pattern
//     has a term without ?, the ? terms are ignored;
//   - { ... }: events whose message is JSON that satisfies the expression; see
//     compileJSONPattern.
//
// A space-delimited [...] pattern, and one that does not parse, match every
// event, as LocalStack Community matches every event whatever the pattern.
func compilePattern(pattern string) matcher {
	pattern = strings.TrimSpace(pattern)

	var (
		match matcher
		ok    bool
	)

	switch {
	case pattern == "":
		return matchAll
	case pattern[0] == '{':
		if !strings.HasSuffix(pattern, "}") {
			return matchAll
		}

		match, ok = compileJSONPattern(pattern[1 : len(pattern)-1])
	case pattern[0] == '[':
		return matchAll
	case len(pattern) > 1 && pattern[0] == '%' && pattern[len(pattern)-1] == '%' &&
		!strings.Contains(pattern[1:len(pattern)-1], "%"):
		match, ok = compileRegexTerm(pattern[1 : len(pattern)-1])
	default:
		match, ok = compileTerms(pattern)
	}

	if !ok {
		return matchAll
	}

	return match
}

// compileRegexTerm is the matcher of a %regex% pattern.
func compileRegexTerm(expr string) (matcher, bool) {
	re, ok := compileRegex(expr)
	if !ok {
		return nil, false
	}

	return re.MatchString, true
}

// maxRegexInst bounds the program a pattern's regular expression compiles to.
// The 1,024-character pattern bound does not bound it: a repeat such as
// (.?.?…){1000} expands to about a million instructions, about 200 MB and
// seconds per event. AWS's own regex subset (character classes, a few
// quantifiers, at most two alternations) compiles to far fewer than this.
const maxRegexInst = 2000

// compileRegex compiles expr, or refuses it when it does not parse or its
// program passes maxRegexInst. It counts the program before regexp.Compile
// builds the matcher, so a refused expression costs only its parse.
func compileRegex(expr string) (*regexp.Regexp, bool) {
	parsed, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return nil, false
	}

	prog, err := syntax.Compile(parsed.Simplify())
	if err != nil || len(prog.Inst) > maxRegexInst {
		return nil, false
	}

	re, err := regexp.Compile(expr)

	return re, err == nil
}

// blanks are the bytes that separate the terms of a pattern.
const blanks = " \t\n\v\f\r"

func isBlank(b byte) bool { return strings.IndexByte(blanks, b) >= 0 }

// term is one word of a term pattern.
type term struct {
	text string
	// op is '?', '-' or 0 for a plain term.
	op byte
	// quoted is set when any of the term was inside double quotes.
	quoted bool
}

// splitTerms splits a term pattern at blanks outside double quotes, drops the
// quotes, and reads a leading ? or - outside them as the term's op. ok is
// false for a quote left open.
func splitTerms(pattern string) (terms []term, ok bool) {
	var (
		text    strings.Builder
		current term
		quoted  bool
		started bool
	)

	// By byte: the delimiters are ASCII, and a byte that is not valid UTF-8
	// stays as it is, so the term still matches the message it came from.
	for i := range len(pattern) {
		switch b := pattern[i]; {
		case b == '"':
			quoted, started, current.quoted = !quoted, true, true
		case !quoted && isBlank(b):
			if started {
				current.text = text.String()
				terms, current, started = append(terms, current), term{}, false
				text.Reset()
			}
		case !started && (b == '?' || b == '-') && i+1 < len(pattern) && !isBlank(pattern[i+1]):
			current.op, started = b, true
		default:
			text.WriteByte(b)

			started = true
		}
	}

	if quoted {
		return nil, false
	}

	if started {
		current.text = text.String()
		terms = append(terms, current)
	}

	return terms, true
}

// needle is one compiled term: text the message must contain, or a regular
// expression it must match.
type needle struct {
	text string
	re   *regexp.Regexp
}

func (n *needle) in(message string) bool {
	if n.re != nil {
		return n.re.MatchString(message)
	}

	return strings.Contains(message, n.text)
}

// compile is the needle of one term: its text, or its regular expression when
// it is written %regex%.
func (t term) compile() (needle, bool) {
	if t.quoted || len(t.text) < 2 || t.text[0] != '%' || t.text[len(t.text)-1] != '%' {
		return needle{text: t.text}, true
	}

	re, ok := compileRegex(t.text[1 : len(t.text)-1])

	return needle{re: re}, ok
}

// anyIn reports whether one of needles is in message.
func anyIn(needles []needle, message string) bool {
	for i := range needles {
		if needles[i].in(message) {
			return true
		}
	}

	return false
}

// compileTerms is the matcher of a pattern of terms.
func compileTerms(pattern string) (matcher, bool) {
	terms, ok := splitTerms(pattern)
	if !ok {
		return nil, false
	}

	var all, anyOf, none []needle

	for _, t := range terms {
		// A term of blanks or nothing asks nothing of the message: " " is
		// the user guide's pattern for every event.
		if strings.Trim(t.text, blanks) == "" {
			continue
		}

		m, ok := t.compile()
		if !ok {
			return nil, false
		}

		switch t.op {
		case '?':
			anyOf = append(anyOf, m)
		case '-':
			none = append(none, m)
		default:
			all = append(all, m)
		}
	}

	if len(all) > 0 || len(none) > 0 {
		anyOf = nil
	}

	return func(message string) bool {
		for i := range all {
			if !all[i].in(message) {
				return false
			}
		}

		return !anyIn(none, message) && (len(anyOf) == 0 || anyIn(anyOf, message))
	}, true
}

// compileJSONPattern is the matcher of the body of a { ... } pattern. ok is
// false for a body outside the syntax json-pattern.go describes.
func compileJSONPattern(body string) (matcher, bool) {
	p := &jsonParser{text: body}

	root, ok := p.expr()
	if !ok || !p.done() {
		return nil, false
	}

	// A message with no backslash escapes nothing, so a string value in it is
	// written as it is and lacking one the root must find, it cannot match.
	needles := root.needles()

	return func(message string) bool {
		if strings.IndexByte(message, '\\') < 0 && !containsEvery(message, needles) {
			return false
		}

		var doc any
		if json.Unmarshal([]byte(message), &doc, jsontext.AllowInvalidUTF8(true)) != nil {
			return false
		}

		return root.match(doc)
	}, true
}

// containsEvery reports whether message contains every needle.
func containsEvery(message string, needles []string) bool {
	for _, needle := range needles {
		if !strings.Contains(message, needle) {
			return false
		}
	}

	return true
}
