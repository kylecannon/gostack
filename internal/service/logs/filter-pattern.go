package logs

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strconv"
	"strings"
)

// matcher decides whether an event's message matches a filter pattern.
type matcher func(message string) bool

// matchAll is the matcher of an empty pattern and of one outside the subset.
func matchAll(string) bool { return true }

// compilePattern returns the matcher of a FilterLogEvents filterPattern. The
// subset it understands:
//
//   - empty or blank: every event;
//   - terms, bare or "quoted": events that contain every term, case-sensitive;
//   - ?term: events that contain at least one of the ? terms;
//   - -term: events that contain none of the - terms;
//   - { $.a.b = "v" }, with = != < <= > >=, a quoted or bare string, a number
//     or *, joined by && or ||: events whose message is a JSON object whose
//     field compares so. && binds tighter than ||; parentheses are not read.
//
// A pattern outside the subset, such as a space-delimited [...] pattern,
// matches every event, as LocalStack Community matches every event whatever
// the pattern.
func compilePattern(pattern string) matcher {
	pattern = strings.TrimSpace(pattern)

	switch {
	case pattern == "":
		return matchAll
	case strings.HasPrefix(pattern, "{") && strings.HasSuffix(pattern, "}"):
		return compileJSONPattern(pattern[1 : len(pattern)-1])
	case strings.HasPrefix(pattern, "["):
		return matchAll
	}

	return compileTerms(pattern)
}

// splitTerms splits a term pattern at blanks outside double quotes, and drops
// the quotes. ok is false for a quote left open.
func splitTerms(pattern string) (terms []string, ok bool) {
	var (
		term    strings.Builder
		quoted  bool
		started bool
	)

	// By byte: the delimiters are ASCII, and a byte that is not valid UTF-8
	// stays as it is, so the term still matches the message it came from.
	for i := range len(pattern) {
		switch b := pattern[i]; {
		case b == '"':
			quoted, started = !quoted, true
		case !quoted && (b == ' ' || b == '\t'):
			if started {
				terms, started = append(terms, term.String()), false
				term.Reset()
			}
		default:
			term.WriteByte(b)

			started = true
		}
	}

	if quoted {
		return nil, false
	}

	if started {
		terms = append(terms, term.String())
	}

	return terms, true
}

// compileTerms is the matcher of a pattern of terms.
func compileTerms(pattern string) matcher {
	terms, ok := splitTerms(pattern)
	if !ok {
		return matchAll
	}

	var all, anyOf, none []string

	for _, t := range terms {
		switch {
		case len(t) > 1 && t[0] == '?':
			anyOf = append(anyOf, t[1:])
		case len(t) > 1 && t[0] == '-':
			none = append(none, t[1:])
		case t == "":
			// An empty term asks nothing of the message.
		default:
			all = append(all, t)
		}
	}

	return func(message string) bool {
		for _, t := range all {
			if !strings.Contains(message, t) {
				return false
			}
		}

		for _, t := range none {
			if strings.Contains(message, t) {
				return false
			}
		}

		if len(anyOf) == 0 {
			return true
		}

		for _, t := range anyOf {
			if strings.Contains(message, t) {
				return true
			}
		}

		return false
	}
}

// comparison is one $.path op value of a JSON pattern.
type comparison struct {
	path []string
	op   string
	// text is the value, unquoted. wildcard is set for a bare *: any value
	// of the field.
	text     string
	number   float64
	isNumber bool
	wildcard bool
}

// operators are the JSON pattern's comparisons, longest first so that <=
// is not read as <.
var operators = []string{"!=", "<=", ">=", "=", "<", ">"}

// alternative is one ||-separated part of a JSON pattern: comparisons that
// must all hold, and the text a message that satisfies them must contain.
type alternative struct {
	ands []comparison
	// needles are the quoted string values the = comparisons ask for. A message
	// that escapes nothing and lacks one of them cannot match, so it is not
	// decoded.
	needles []string
}

// plainValue reports whether every json encoder writes s inside quotes as it
// is: letters, digits and a few punctuation marks, nothing that is escaped.
func plainValue(s string) bool {
	for i := range len(s) {
		b := s[i]
		if (b < 'a' || b > 'z') && (b < 'A' || b > 'Z') && (b < '0' || b > '9') && !strings.ContainsRune(" _.:-@", rune(b)) {
			return false
		}
	}

	return true
}

// compileJSONPattern is the matcher of the body of a { ... } pattern.
func compileJSONPattern(body string) matcher {
	var ors []alternative

	for part := range strings.SplitSeq(body, "||") {
		var alt alternative

		for text := range strings.SplitSeq(part, "&&") {
			c, ok := parseComparison(strings.TrimSpace(text))
			if !ok {
				return matchAll
			}

			alt.ands = append(alt.ands, c)

			if c.op == "=" && !c.isNumber && !c.wildcard && plainValue(c.text) {
				alt.needles = append(alt.needles, `"`+c.text+`"`)
			}
		}

		ors = append(ors, alt)
	}

	return func(message string) bool {
		// A message with no backslash escapes nothing, so a string value in it
		// is written as it is and the needles can rule an alternative out.
		escapes := strings.IndexByte(message, '\\') >= 0
		possible := make([]bool, len(ors))
		anyPossible := false

		for i := range ors {
			possible[i] = escapes || containsEvery(message, ors[i].needles)
			anyPossible = anyPossible || possible[i]
		}

		if !anyPossible {
			return false
		}

		var doc map[string]any
		if json.Unmarshal([]byte(message), &doc, jsontext.AllowInvalidUTF8(true)) != nil {
			return false
		}

		for i := range ors {
			if possible[i] && allMatch(doc, ors[i].ands) {
				return true
			}
		}

		return false
	}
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

// allMatch reports whether doc satisfies every comparison.
func allMatch(doc map[string]any, ands []comparison) bool {
	for i := range ands {
		if !ands[i].match(doc) {
			return false
		}
	}

	return true
}

// parseComparison reads "$.a.b op value".
func parseComparison(text string) (comparison, bool) {
	rest, found := strings.CutPrefix(text, "$.")
	if !found {
		return comparison{}, false
	}

	var c comparison

	at := strings.IndexAny(rest, "!=<> ")
	if at <= 0 {
		return comparison{}, false
	}

	c.path = strings.Split(rest[:at], ".")
	rest = strings.TrimSpace(rest[at:])

	for _, op := range operators {
		if value, ok := strings.CutPrefix(rest, op); ok {
			c.op = op
			rest = strings.TrimSpace(value)

			break
		}
	}

	if c.op == "" || rest == "" {
		return comparison{}, false
	}

	switch {
	case rest == "*":
		c.wildcard = true
	case len(rest) >= 2 && rest[0] == '"' && rest[len(rest)-1] == '"':
		c.text = rest[1 : len(rest)-1]
	default:
		c.text = rest
		n, err := strconv.ParseFloat(rest, 64)
		if err == nil {
			c.number, c.isNumber = n, true
		}
	}

	if !c.isNumber && c.op != "=" && c.op != "!=" {
		return comparison{}, false
	}

	return c, true
}

// match reports whether the field of doc at c's path compares as c says.
func (c *comparison) match(doc map[string]any) bool {
	var value any = doc

	for _, key := range c.path {
		object, ok := value.(map[string]any)
		if !ok {
			return false
		}

		value, ok = object[key]
		if !ok {
			return false
		}
	}

	if c.wildcard {
		return c.op == "="
	}

	if c.isNumber {
		n, ok := value.(float64)
		if !ok {
			return c.op == "!="
		}

		return compareNumbers(n, c.op, c.number)
	}

	s, ok := value.(string)
	equal := ok && s == c.text

	if c.op == "=" {
		return equal
	}

	return !equal
}

// compareNumbers applies op to a and b.
func compareNumbers(a float64, op string, b float64) bool {
	switch op {
	case "=":
		return a == b
	case "!=":
		return a != b
	case "<":
		return a < b
	case "<=":
		return a <= b
	case ">":
		return a > b
	}

	return a >= b
}
