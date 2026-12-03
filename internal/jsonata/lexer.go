package jsonata

import (
	"math"
	"strconv"
	"unicode/utf16"
)

func isOperatorChar(c uint16) bool {
	switch c {
	case '.', '[', ']', '{', '}', '(', ')', ',', '@', '#', ';', ':', '?', '+', '-',
		'*', '/', '%', '|', '=', '<', '>', '^', '&', '!', '~':
		return true
	}
	return false
}

func isSpace(c uint16) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v'
}

const (
	tokName         = "name"
	tokVariable     = "variable"
	tokOperator     = "operator"
	tokString       = "string"
	tokNumber       = "number"
	tokValue        = "value"
	tokRegex        = "regex"
	tokTemplate     = "template"
	tokTemplateText = "template-text"
	tokTemplateEnd  = "template-end"
)

type token struct {
	typ      string
	value    any
	position int
}

type templateState struct {
	close string
	depth int
}

// lexer is the tokenizer from parser.js. It works on UTF-16 code units so
// that positions match jsonata-js.
type lexer struct {
	src       []uint16
	pos       int
	templates []*templateState
}

func newLexer(src string) *lexer {
	return &lexer{src: encodeUTF16(src)}
}

func (l *lexer) at(i int) uint16 {
	if i < 0 || i >= len(l.src) {
		return 0
	}
	return l.src[i]
}

func (l *lexer) has(i int) bool { return i >= 0 && i < len(l.src) }

func (l *lexer) str(from, to int) string {
	from = max(from, 0)
	to = min(to, len(l.src))
	if from >= to {
		return ""
	}
	return decodeUTF16(l.src[from:to])
}

func (l *lexer) startsWith(i int, s string) bool {
	for k := range len(s) {
		if !l.has(i+k) || l.src[i+k] != uint16(s[k]) {
			return false
		}
	}
	return true
}

func (l *lexer) create(typ string, value any) *token {
	return &token{typ: typ, value: value, position: l.pos}
}

func syntaxError(code string, position int, tok any) *Error {
	e := &Error{Code: code, Token: tok}
	e.setPosition(position)
	return e
}

func (l *lexer) scanRegex() *jsRegex {
	start := l.pos
	depth := 0
	isClosingSlash := func(p int) bool {
		if l.at(p) == '/' && depth == 0 {
			backslashes := 0
			for l.at(p-(backslashes+1)) == '\\' {
				backslashes++
			}
			return backslashes%2 == 0
		}
		return false
	}
	for l.pos < len(l.src) {
		c := l.src[l.pos]
		if isClosingSlash(l.pos) {
			pattern := l.str(start, l.pos)
			if pattern == "" {
				panic(syntaxError("S0301", l.pos, nil))
			}
			l.pos++
			fstart := l.pos
			for l.at(l.pos) == 'i' || l.at(l.pos) == 'm' {
				l.pos++
			}
			flags := l.str(fstart, l.pos)
			re, err := compileJSRegex(pattern, flags)
			if err != nil {
				err.setPosition(l.pos)
				panic(err)
			}
			return re
		}
		if (c == '(' || c == '[' || c == '{') && l.at(l.pos-1) != '\\' {
			depth++
		}
		if (c == ')' || c == ']' || c == '}') && l.at(l.pos-1) != '\\' {
			depth--
		}
		l.pos++
	}
	panic(syntaxError("S0302", l.pos, nil))
}

func jsonEscape(c uint16) (uint16, bool) {
	switch c {
	case '"', '\\', '/':
		return c, true
	case 'b':
		return '\b', true
	case 'f':
		return '\f', true
	case 'n':
		return '\n', true
	case 'r':
		return '\r', true
	case 't':
		return '\t', true
	}
	return 0, false
}

// scanEscape reads the escape at l.pos (after the backslash) and appends the
// code unit it stands for.
func (l *lexer) scanEscape(out []uint16) []uint16 {
	if !l.has(l.pos) {
		panic(syntaxError("S0103", l.pos, ""))
	}
	c := l.src[l.pos]
	if r, ok := jsonEscape(c); ok {
		return append(out, r)
	}
	if c == 'u' {
		hex := l.str(l.pos+1, l.pos+5)
		if len(hex) == 4 {
			v, err := strconv.ParseUint(hex, 16, 16)
			if err == nil {
				l.pos += 4
				return append(out, uint16(v))
			}
		}
		panic(syntaxError("S0104", l.pos, nil))
	}
	panic(syntaxError("S0103", l.pos, l.str(l.pos, l.pos+1)))
}

// templateEscapes are the characters a template's text may escape, as
// UTF-16 units: { } < > « ».
const templateEscapes = "{}<>«»"

func containsUnit(set string, c uint16) bool {
	for _, r := range set {
		if r == rune(c) {
			return true
		}
	}
	return false
}

func (l *lexer) nextTemplateToken(t *templateState) *token {
	if l.pos >= len(l.src) {
		return nil
	}
	if l.isTemplateClose(t) {
		l.pos += len(utf16.Encode([]rune(t.close)))
		l.templates = l.templates[:len(l.templates)-1]
		return l.create(tokTemplateEnd, t.close)
	}
	var text []uint16
	for l.pos < len(l.src) && l.src[l.pos] != '{' && !l.isTemplateClose(t) {
		c := l.src[l.pos]
		switch c {
		case '\\':
			l.pos++
			if !l.has(l.pos) {
				panic(syntaxError("S0103", l.pos, ""))
			}
			if containsUnit(templateEscapes, l.src[l.pos]) {
				text = append(text, l.src[l.pos])
			} else {
				text = l.scanEscape(text)
			}
		case '}':
			panic(syntaxError("S0108", l.pos+1, "}"))
		default:
			text = append(text, c)
		}
		l.pos++
	}
	return l.create(tokTemplateText, decodeUTF16(text))
}

func (l *lexer) isTemplateClose(t *templateState) bool {
	if t.close == "»" {
		return l.at(l.pos) == 0xBB
	}
	return l.startsWith(l.pos, t.close)
}

// next returns the next token, or nil at the end. infix is the lexer's
// prefix argument: true where an operand cannot start, which turns off
// regex literals and the << template opener. A comment is skipped in a loop,
// not by recursion, so a run of comments cannot exhaust the stack.
func (l *lexer) next(infix bool) *token {
	for {
		tok, comment := l.nextOrComment(infix)
		if !comment {
			return tok
		}
	}
}

// nextOrComment is one step of next: a token, or true when it skipped a
// comment and next has to look again.
func (l *lexer) nextOrComment(infix bool) (*token, bool) {
	if len(l.templates) > 0 {
		t := l.templates[len(l.templates)-1]
		if t.depth == 0 && l.at(l.pos) != '{' {
			return l.nextTemplateToken(t), false
		}
	}
	if l.pos >= len(l.src) {
		return nil, false
	}
	for l.pos < len(l.src) && isSpace(l.src[l.pos]) {
		l.pos++
	}
	c := l.at(l.pos)
	if c == '/' && l.at(l.pos+1) == '*' {
		start := l.pos
		l.pos += 2
		c = l.at(l.pos)
		for c != '*' || l.at(l.pos+1) != '/' {
			l.pos++
			c = l.at(l.pos)
			if l.pos >= len(l.src) {
				panic(syntaxError("S0106", start, nil))
			}
		}
		l.pos += 2
		return nil, true
	}
	if !l.has(l.pos) {
		return l.nameToken(), false
	}
	if !infix && c == '/' {
		l.pos++
		return l.create(tokRegex, l.scanRegex()), false
	}
	if c == 0xAB {
		l.pos++
		l.templates = append(l.templates, &templateState{close: "»"})
		return l.create(tokTemplate, "«"), false
	}
	if c == '<' && !infix && l.at(l.pos+1) == '<' {
		l.pos += 2
		l.templates = append(l.templates, &templateState{close: ">>"})
		return l.create(tokTemplate, "<<"), false
	}
	two := ""
	if l.has(l.pos + 1) {
		two = string([]rune{rune(c), rune(l.src[l.pos+1])})
	}
	switch two {
	case "..", ":=", "!=", ">=", "<=", "**", "~>", "?:", "??":
		l.pos += 2
		return l.create(tokOperator, two), false
	}
	if isOperatorChar(c) {
		l.pos++
		if len(l.templates) > 0 {
			t := l.templates[len(l.templates)-1]
			switch c {
			case '{':
				t.depth++
			case '}':
				t.depth--
			default:
			}
		}
		return l.create(tokOperator, string(rune(c))), false
	}
	if c == '"' || c == '\'' {
		quote := c
		l.pos++
		var s []uint16
		for l.pos < len(l.src) {
			c = l.src[l.pos]
			switch c {
			case '\\':
				l.pos++
				s = l.scanEscape(s)
			case quote:
				l.pos++
				return l.create(tokString, decodeUTF16(s)), false
			default:
				s = append(s, c)
			}
			l.pos++
		}
		panic(syntaxError("S0101", l.pos, nil))
	}
	if n := l.numberLength(); n > 0 {
		lit := l.str(l.pos, l.pos+n)
		f, err := strconv.ParseFloat(lit, 64)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			panic(syntaxError("S0102", l.pos, lit))
		}
		l.pos += n
		return l.create(tokNumber, f), false
	}
	if c == '`' {
		l.pos++
		for end := l.pos; end < len(l.src); end++ {
			if l.src[end] == '`' {
				name := l.str(l.pos, end)
				l.pos = end + 1
				return l.create(tokName, name), false
			}
		}
		l.pos = len(l.src)
		panic(syntaxError("S0105", l.pos, nil))
	}
	return l.nameToken(), false
}

// numberLength matches -?(0|[1-9][0-9]*)(\.[0-9]+)?([Ee][-+]?[0-9]+)? at l.pos.
func (l *lexer) numberLength() int {
	digit := func(i int) bool { c := l.at(i); return l.has(i) && c >= '0' && c <= '9' }
	i := l.pos
	if l.at(i) == '-' {
		i++
	}
	switch {
	case l.at(i) == '0' && l.has(i):
		i++
	case digit(i):
		for digit(i) {
			i++
		}
	default:
		return 0
	}
	if l.at(i) == '.' && digit(i+1) {
		i++
		for digit(i) {
			i++
		}
	}
	if c := l.at(i); (c == 'e' || c == 'E') && l.has(i) {
		j := i + 1
		if l.at(j) == '+' || l.at(j) == '-' {
			j++
		}
		if digit(j) {
			for digit(j) {
				j++
			}
			i = j
		}
	}
	return i - l.pos
}

func (l *lexer) nameToken() *token {
	i := l.pos
	for i < len(l.src) && !isSpace(l.src[i]) && !isOperatorChar(l.src[i]) {
		i++
	}
	if l.at(l.pos) == '$' && l.has(l.pos) {
		name := l.str(l.pos+1, i)
		l.pos = i
		return l.create(tokVariable, name)
	}
	name := l.str(l.pos, i)
	l.pos = i
	switch name {
	case "or", "in", "and":
		return l.create(tokOperator, name)
	case "true":
		return l.create(tokValue, true)
	case "false":
		return l.create(tokValue, false)
	case "null":
		return l.create(tokValue, Null{})
	}
	if l.pos == len(l.src) && name == "" {
		return nil
	}
	return l.create(tokName, name)
}
