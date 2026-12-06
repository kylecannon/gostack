package lambda

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/kylecannon/gostack/internal/service/sns/envelope"
)

// jsonNull is JSON's null.
const jsonNull = "null"

// pyFrame is one open object or array while pyDumps rewrites a document.
type pyFrame struct {
	object bool
	// tokens counts what the container holds so far: in an object, a name
	// and its value are a token each.
	tokens int
}

// pyDumps rewrites a JSON document as Python's json.dumps writes the value
// json.loads makes of it: members in the order they were written, every
// string with ensure_ascii, a number with a fraction or an exponent as a
// float's repr, and the separators ", " and ": ". LocalStack's Lambda writes
// the messages it sends to topics and dead-letter queues so, and a message's
// MD5 is of those bytes.
func pyDumps(raw []byte) ([]byte, error) {
	return rewritePy(raw, ", ", ": ")
}

// pyDumpsCompact is pyDumps with the separators "," and ":", as LocalStack
// writes a destination's message to a queue.
func pyDumpsCompact(raw []byte) ([]byte, error) {
	return rewritePy(raw, ",", ":")
}

// rewritePy is pyDumps with the separators given.
func rewritePy(raw []byte, comma, colon string) ([]byte, error) {
	dec := jsontext.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(true))
	out := make([]byte, 0, len(raw)+len(raw)/8)

	var stack []pyFrame

	for {
		tok, err := dec.ReadToken()
		if errors.Is(err, io.EOF) {
			return out, nil
		}

		if err != nil {
			return nil, fmt.Errorf("rewrite json: %w", err)
		}

		kind := tok.Kind()
		if kind == '}' || kind == ']' {
			stack = stack[:len(stack)-1]
			out = append(out, byte(kind))

			continue
		}

		if n := len(stack); n > 0 {
			top := &stack[n-1]

			switch {
			case top.object && top.tokens%2 == 1:
				out = append(out, colon...)
			case top.tokens > 0:
				out = append(out, comma...)
			default:
			}

			top.tokens++
		}

		out = appendToken(out, tok)

		if kind == '{' || kind == '[' {
			stack = append(stack, pyFrame{object: kind == '{'})
		}
	}
}

// appendToken writes one token as Python writes the value.
func appendToken(out []byte, tok jsontext.Token) []byte {
	switch tok.Kind() {
	case '"':
		return envelope.AppendJSONDumps(out, tok.String())
	case '0':
		return appendPyNumber(out, tok.String())
	case 't':
		return append(out, "true"...)
	case 'f':
		return append(out, "false"...)
	case 'n':
		return append(out, jsonNull...)
	default:
		return append(out, byte(tok.Kind()))
	}
}

// pyFloatExponent is where Python's float repr turns to an exponent.
const pyFloatExponent = 16

// appendPyNumber writes a JSON number as json.loads then json.dumps does: an
// integer as written, anything else as the repr of its float.
func appendPyNumber(out []byte, literal string) []byte {
	if !strings.ContainsAny(literal, ".eE") {
		return append(out, literal...)
	}

	f, err := strconv.ParseFloat(literal, 64)
	if err != nil || math.IsInf(f, 0) {
		return append(out, literal...)
	}

	sci := strconv.FormatFloat(f, 'e', -1, 64)
	mantissa, exp, _ := strings.Cut(sci, "e")

	e, _ := strconv.Atoi(exp)
	if e >= -4 && e < pyFloatExponent {
		s := strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}

		return append(out, s...)
	}

	sign := "+"
	if e < 0 {
		sign, e = "-", -e
	}

	digits := strconv.Itoa(e)
	if len(digits) < 2 { //nolint:mnd // Python writes at least two exponent digits
		digits = "0" + digits
	}

	return append(out, mantissa+"e"+sign+digits...)
}
