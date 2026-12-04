package asl

import (
	"slices"
	"strings"
)

// intrinsicFunctions are the names after "States." of the intrinsic functions
// a JSONPath state may call.
var intrinsicFunctions = []string{
	"Array", "ArrayContains", "ArrayGetItem", "ArrayLength", "ArrayPartition", "ArrayRange", "ArrayUnique",
	"Base64Decode", "Base64Encode", "Format", "Hash", "JsonMerge", "JsonToString", "MathAdd", "MathRandom",
	"StringSplit", "StringToJson", "UUID",
}

// maxIntrinsicDepth bounds how deeply calls may nest, so a hostile definition
// cannot exhaust the stack.
const maxIntrinsicDepth = 64

// validIntrinsic reports whether text is one intrinsic function call:
// States.<Name>(<args>), where each argument is a quoted string, a number,
// true, false, null, a path ($..., $$..., $name) or another call. Inside a
// string a backslash may only escape ', {, } or itself, as AWS's grammar
// allows.
func validIntrinsic(text string) bool {
	p := intrinsicParser{text: text}
	if !p.call(0) {
		return false
	}

	p.space()

	return p.pos == len(p.text)
}

type intrinsicParser struct {
	text string
	pos  int
}

func (p *intrinsicParser) space() {
	for p.pos < len(p.text) && (p.text[p.pos] == ' ' || p.text[p.pos] == '\t' || p.text[p.pos] == '\n') {
		p.pos++
	}
}

func (p *intrinsicParser) peek() byte {
	if p.pos < len(p.text) {
		return p.text[p.pos]
	}

	return 0
}

// call reads States.<Name>(args).
func (p *intrinsicParser) call(depth int) bool {
	if depth > maxIntrinsicDepth || !strings.HasPrefix(p.text[p.pos:], "States.") {
		return false
	}

	p.pos += len("States.")

	start := p.pos
	for p.pos < len(p.text) && isLetter(p.text[p.pos]) {
		p.pos++
	}

	if !slices.Contains(intrinsicFunctions, p.text[start:p.pos]) || p.peek() != '(' {
		return false
	}

	p.pos++
	p.space()

	if p.peek() == ')' {
		p.pos++

		return true
	}

	for {
		p.space()

		if !p.argument(depth) {
			return false
		}

		p.space()

		switch p.peek() {
		case ',':
			p.pos++
		case ')':
			p.pos++

			return true
		default:
			return false
		}
	}
}

// argument reads one argument of a call.
func (p *intrinsicParser) argument(depth int) bool {
	switch c := p.peek(); {
	case c == '\'':
		return p.quoted()
	case c == '$':
		return p.path()
	case c == '-' || isDigit(c):
		return p.number()
	case strings.HasPrefix(p.text[p.pos:], "States."):
		return p.call(depth + 1)
	}

	for _, word := range []string{"true", "false", "null"} {
		if strings.HasPrefix(p.text[p.pos:], word) {
			p.pos += len(word)

			return true
		}
	}

	return false
}

// quoted reads a single-quoted string.
func (p *intrinsicParser) quoted() bool {
	p.pos++

	for p.pos < len(p.text) {
		switch p.text[p.pos] {
		case '\'':
			p.pos++

			return true
		case '\\':
			if p.pos+1 >= len(p.text) || !strings.ContainsRune(`'{}\`, rune(p.text[p.pos+1])) {
				return false
			}

			p.pos += 2
		default:
			p.pos++
		}
	}

	return false
}

// path reads a path argument: everything up to the ',' or ')' that ends the
// argument outside brackets, parentheses and quotes.
func (p *intrinsicParser) path() bool {
	depth := 0

	var quote byte

	for p.pos < len(p.text) {
		c := p.text[p.pos]

		switch {
		case quote != 0 && c == '\\':
			p.pos++
		case quote != 0 && c == quote:
			quote = 0
		case quote != 0:
		case c == '\'' || c == '"':
			quote = c
		case c == '[' || c == '(':
			depth++
		case c == ']' || c == ')':
			if depth == 0 {
				return true
			}

			depth--
		case c == ',' && depth == 0:
			return true
		default:
		}

		p.pos++
	}

	return false
}

// number reads an integer or a decimal, optionally negative.
func (p *intrinsicParser) number() bool {
	if p.peek() == '-' {
		p.pos++
	}

	start := p.pos
	for p.pos < len(p.text) && (isDigit(p.text[p.pos]) || p.text[p.pos] == '.') {
		p.pos++
	}

	return p.pos > start
}

func isLetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || isDigit(c)
}

func isDigit(c byte) bool {
	return c >= '0' && c <= '9'
}
