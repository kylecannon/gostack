package logs

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The JSON filter pattern, as the CloudWatch Logs user guide ("Filter pattern
// syntax", "Using filter patterns to match terms in JSON log events")
// describes it:
//
//	expr       = and { "||" and }
//	and        = unary { "&&" unary }
//	unary      = comparison | "(" expr ")"
//	comparison = selector ( op value | "IS" ("NULL" | "TRUE" | "FALSE") | "NOT" "EXISTS" )
//	selector   = "$" segment { segment }
//	segment    = subscript | "." subscript | "." name | ".*"
//	subscript  = "[" index "]" | "[*]" | "['" text "']"
//	value      = "quoted" | %regex% | number | bare
//
// && binds tighter than ||. A name is letters, digits, - and _; the text of a
// quoted subscript is any text without a ]. An op is one
// of = != < <= > >=; the four orderings take a number only. A number is an
// integer or decimal with an optional sign and exponent; any other bare value,
// such as Inf or 0x10, is a string. A * in a quoted or bare string is a
// wildcard for any text. A * in a selector stands for every element of an
// array or every field of an object, and the comparison holds when it holds
// for one of them.
//
// A selector that points to an object or an array matches with no op, as the
// user guide says: neither = nor !=. One that points nowhere matches only NOT
// EXISTS. A string value is compared with a string field, a number with a
// number field; != holds for a field of the other kind.

// jsonNode is one node of a parsed JSON pattern: a comparison, or nodes
// joined by && or ||.
type jsonNode struct {
	// join is "&&" or "||" for a node of nodes, and empty for a comparison.
	join  string
	nodes []*jsonNode
	cmp   *jsonComparison
}

func (n *jsonNode) match(doc any) bool {
	switch n.join {
	case "&&":
		for _, node := range n.nodes {
			if !node.match(doc) {
				return false
			}
		}

		return true
	case "||":
		return slices.ContainsFunc(n.nodes, func(node *jsonNode) bool { return node.match(doc) })
	default:
		return n.cmp.match(doc)
	}
}

// needles are text a message must contain for the node to hold, in a message
// that escapes nothing.
func (n *jsonNode) needles() []string {
	switch n.join {
	case "&&":
		var all []string
		for _, node := range n.nodes {
			all = append(all, node.needles()...)
		}

		return all
	case "||":
		return nil
	default:
		return n.cmp.needles()
	}
}

// segment is one step of a selector: a field name, an array index, or every
// element (wildcard).
type segment struct {
	name     string
	index    int
	isIndex  bool
	wildcard bool
}

// valueKind is the kind of value a comparison compares with.
type valueKind int

const (
	kindText valueKind = iota
	kindGlob
	kindRegex
	kindNumber
	kindNull
	kindTrue
	kindFalse
	kindMissing
)

// jsonComparison is one selector, op and value.
type jsonComparison struct {
	path []segment
	// wild is set when a segment of path is a wildcard.
	wild   bool
	op     string
	kind   valueKind
	text   string
	number float64
	glob   *regexp.Regexp
	regex  *regexp.Regexp
}

func (c *jsonComparison) needles() []string {
	if c.op == "=" && c.kind == kindText && plainValue(c.text) {
		return []string{`"` + c.text + `"`}
	}

	return nil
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

func (c *jsonComparison) match(doc any) bool {
	if !c.wild {
		v, found := walk(doc, c.path)
		if c.kind == kindMissing {
			return !found
		}

		return found && c.holds(v)
	}

	values := resolve(doc, c.path)

	if c.kind == kindMissing {
		return len(values) == 0
	}

	return slices.ContainsFunc(values, c.holds)
}

// walk returns the value at a path with no wildcard in doc, and whether there
// is one.
func walk(doc any, path []segment) (any, bool) {
	v := doc

	for _, seg := range path {
		switch node := v.(type) {
		case map[string]any:
			field, ok := node[seg.name]
			if !ok || seg.isIndex {
				return nil, false
			}

			v = field
		case []any:
			if !seg.isIndex || seg.index >= len(node) {
				return nil, false
			}

			v = node[seg.index]
		default:
			return nil, false
		}
	}

	return v, true
}

// resolve returns the values at path in doc: none when it points nowhere, and
// one for each element a wildcard stands for.
func resolve(doc any, path []segment) []any {
	values := []any{doc}

	for _, seg := range path {
		var next []any

		for _, v := range values {
			switch node := v.(type) {
			case map[string]any:
				if seg.wildcard {
					for _, field := range node {
						next = append(next, field)
					}
				} else if field, ok := node[seg.name]; ok && !seg.isIndex {
					next = append(next, field)
				}
			case []any:
				if seg.wildcard {
					next = append(next, node...)
				} else if seg.isIndex && seg.index < len(node) {
					next = append(next, node[seg.index])
				}
			default:
				// A scalar has no fields or elements.
			}
		}

		values = next
	}

	return values
}

// holds reports whether one value at the selector satisfies the comparison.
func (c *jsonComparison) holds(v any) bool {
	switch v.(type) {
	case map[string]any, []any:
		return false
	default:
	}

	switch c.kind {
	case kindNull:
		return v == nil
	case kindTrue, kindFalse:
		b, ok := v.(bool)

		return ok && b == (c.kind == kindTrue)
	case kindNumber:
		n, ok := v.(float64)
		if !ok {
			return c.op == "!="
		}

		return compareNumbers(n, c.op, c.number)
	default:
		return c.matchesText(v) == (c.op == "=")
	}
}

// matchesText reports whether a value equals c's string, or matches its
// wildcard or regular expression.
func (c *jsonComparison) matchesText(v any) bool {
	text, ok := textOf(v, c.kind)

	switch {
	case !ok:
		return false
	case c.kind == kindGlob:
		return c.glob.MatchString(text)
	case c.kind == kindRegex:
		return c.regex.MatchString(text)
	default:
		return text == c.text
	}
}

// textOf is the text a string comparison reads of a value: a string as it is,
// and for a wildcard or a regular expression a number as JSON writes it.
func textOf(v any, kind valueKind) (string, bool) {
	switch value := v.(type) {
	case string:
		return value, true
	case float64:
		if kind == kindGlob || kind == kindRegex {
			return strconv.FormatFloat(value, 'f', -1, 64), true
		}
	default:
	}

	return "", false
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

// jsonParser reads a JSON pattern's body. Each method reports false for text
// outside the syntax.
type jsonParser struct {
	text string
	at   int
	// budget is what the pattern's regular expressions may still compile to.
	budget *regexBudget
}

func (p *jsonParser) skipBlanks() {
	for p.at < len(p.text) && (p.text[p.at] == ' ' || p.text[p.at] == '\t') {
		p.at++
	}
}

// eat consumes token after any blanks when it comes next.
func (p *jsonParser) eat(token string) bool {
	p.skipBlanks()

	if strings.HasPrefix(p.text[p.at:], token) {
		p.at += len(token)

		return true
	}

	return false
}

// done reports whether only blanks are left.
func (p *jsonParser) done() bool {
	p.skipBlanks()

	return p.at == len(p.text)
}

func (p *jsonParser) expr() (*jsonNode, bool) {
	return p.joined("||", p.and)
}

func (p *jsonParser) and() (*jsonNode, bool) {
	return p.joined("&&", p.unary)
}

// joined reads one or more nodes with next, separated by join.
func (p *jsonParser) joined(join string, next func() (*jsonNode, bool)) (*jsonNode, bool) {
	joined := &jsonNode{join: join}

	for {
		node, ok := next()
		if !ok {
			return nil, false
		}

		joined.nodes = append(joined.nodes, node)

		if !p.eat(join) {
			break
		}
	}

	if len(joined.nodes) == 1 {
		return joined.nodes[0], true
	}

	return joined, true
}

func (p *jsonParser) unary() (*jsonNode, bool) {
	if p.eat("(") {
		node, ok := p.expr()
		if !ok || !p.eat(")") {
			return nil, false
		}

		return node, true
	}

	return p.comparison()
}

// operators are the comparisons, longest first so that <= is not read as <.
var operators = []string{"!=", "<=", ">=", "=", "<", ">"}

func (p *jsonParser) comparison() (*jsonNode, bool) {
	path, ok := p.selector()
	if !ok {
		return nil, false
	}

	c := &jsonComparison{path: path, wild: slices.ContainsFunc(path, func(seg segment) bool { return seg.wildcard })}

	switch {
	case p.eat("IS"):
		switch {
		case p.eat("NULL"):
			c.kind = kindNull
		case p.eat("TRUE"):
			c.kind = kindTrue
		case p.eat("FALSE"):
			c.kind = kindFalse
		default:
			return nil, false
		}
	case p.eat("NOT"):
		if !p.eat("EXISTS") {
			return nil, false
		}

		c.kind = kindMissing
	default:
		for _, op := range operators {
			if p.eat(op) {
				c.op = op

				break
			}
		}

		if c.op == "" || !p.value(c) {
			return nil, false
		}
	}

	return &jsonNode{cmp: c}, true
}

// selector reads $ and the segments after it.
func (p *jsonParser) selector() ([]segment, bool) {
	if !p.eat("$") {
		return nil, false
	}

	var path []segment

	for p.at < len(p.text) {
		seg, ok, more := p.segment()
		if !more {
			break
		}

		if !ok {
			return nil, false
		}

		path = append(path, seg)
	}

	return path, len(path) > 0
}

// segment reads one step of a selector. more is false when none starts here.
func (p *jsonParser) segment() (seg segment, ok, more bool) {
	switch p.text[p.at] {
	case '.':
		p.at++

		switch {
		case p.at < len(p.text) && p.text[p.at] == '*':
			p.at++

			return segment{wildcard: true}, true, true
		case p.at < len(p.text) && p.text[p.at] == '[':
			seg, ok = p.bracket()

			return seg, ok, true
		}

		name := p.name()

		return segment{name: name}, name != "", true
	case '[':
		seg, ok = p.bracket()

		return seg, ok, true
	}

	return segment{}, false, false
}

// name reads a field name: letters, digits, - and _.
func (p *jsonParser) name() string {
	start := p.at

	for p.at < len(p.text) {
		b := p.text[p.at]
		if (b < 'a' || b > 'z') && (b < 'A' || b > 'Z') && (b < '0' || b > '9') && b != '-' && b != '_' {
			break
		}

		p.at++
	}

	return p.text[start:p.at]
}

// bracket reads [n], [*] or ['name'].
func (p *jsonParser) bracket() (segment, bool) {
	end := strings.IndexByte(p.text[p.at:], ']')
	if end < 0 {
		return segment{}, false
	}

	inside := p.text[p.at+1 : p.at+end]
	p.at += end + 1

	switch {
	case inside == "*":
		return segment{wildcard: true}, true
	case len(inside) >= 2 && inside[0] == '\'' && inside[len(inside)-1] == '\'':
		return segment{name: inside[1 : len(inside)-1]}, true
	}

	index, err := strconv.Atoi(inside)
	if err != nil || index < 0 {
		return segment{}, false
	}

	return segment{index: index, isIndex: true}, true
}

// numberRE is a number of a JSON pattern: an integer or decimal with an
// optional sign and exponent.
var numberRE = regexp.MustCompile(`^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$`)

// value reads the value of a comparison into c.
func (p *jsonParser) value(c *jsonComparison) bool {
	p.skipBlanks()

	if p.at == len(p.text) {
		return false
	}

	var raw string

	switch p.text[p.at] {
	case '"', '%':
		end := strings.IndexByte(p.text[p.at+1:], p.text[p.at])
		if end < 0 {
			return false
		}

		raw = p.text[p.at : p.at+end+2]
	default:
		end := strings.IndexAny(p.text[p.at:], " \t)&|")
		if end < 0 {
			end = len(p.text) - p.at
		}

		raw = p.text[p.at : p.at+end]
	}

	p.at += len(raw)

	return c.setValue(raw, p.budget)
}

// setValue reads raw, one value as written, into c.
func (c *jsonComparison) setValue(raw string, budget *regexBudget) bool {
	ordering := c.op != "=" && c.op != "!="

	switch {
	case raw == "":
		return false
	case raw[0] == '%':
		re, ok := budget.compile(raw[1 : len(raw)-1])
		if !ok || ordering {
			return false
		}

		c.kind, c.regex = kindRegex, re

		return true
	case raw[0] == '"':
		raw = raw[1 : len(raw)-1]
	case numberRE.MatchString(raw):
		n, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			return false
		}

		c.kind, c.number = kindNumber, n

		return true
	default:
	}

	if ordering {
		return false
	}

	c.text = raw

	if strings.Contains(raw, "*") {
		parts := strings.Split(raw, "*")
		for i := range parts {
			parts[i] = regexp.QuoteMeta(parts[i])
		}

		// Compile fails only for text that is not valid UTF-8.
		glob, err := regexp.Compile(`^(?s:` + strings.Join(parts, ".*") + `)$`)
		if err != nil {
			return false
		}

		c.kind, c.glob = kindGlob, glob
	}

	return true
}
