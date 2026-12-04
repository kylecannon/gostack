package asl

import (
	"fmt"
	"strings"
)

// maxLabel is the longest Label a Map state may have, in bytes of UTF-8.
const maxLabel = 40

// labelInvalid lists the bytes a Map state's Label may not hold, in the order
// LocalStack looks for them; the first one found is reported.
var labelInvalid = func() []byte {
	chars := []byte(" ?*<>{}[]:;,\\|^~$#%&`\"")
	for c := range 0x20 {
		chars = append(chars, byte(c))
	}

	for c := 0x7f; c < 0xa0; c++ {
		chars = append(chars, byte(c))
	}

	return chars
}()

// labelFault is what is wrong with a Map state's Label, "" when nothing is.
// The label is checked byte by byte in its UTF-8 form, so a character whose
// encoding holds a byte of 0x80 to 0x9f is refused, as LocalStack refuses it.
func labelFault(label string) string {
	switch {
	case label == "":
		return "Label cannot be empty"
	case len(label) > maxLabel:
		return fmt.Sprintf("Label cannot exceed %d characters", maxLabel)
	}

	for _, c := range labelInvalid {
		if strings.IndexByte(label, c) >= 0 {
			return "Label contains invalid character: '" + escapeByte(c) + "'"
		}
	}

	return ""
}

// escapeByte writes c as Python's unicode-escape codec writes it.
func escapeByte(c byte) string {
	switch {
	case c == '\\':
		return `\\`
	case c == '\t':
		return `\t`
	case c == '\n':
		return `\n`
	case c == '\r':
		return `\r`
	case c < 0x20 || c >= 0x7f:
		return fmt.Sprintf(`\x%02x`, c)
	default:
		return string(c)
	}
}

// valueErrorMessage is the InvalidDefinition message LocalStack gives when
// building a definition raises a ValueError: the exception's name, its
// arguments as Python prints a list of one string, and the definition as sent.
func valueErrorMessage(arg, definition string) string {
	return "Error=ValueError Args=[" + pythonRepr(arg) + "] in definition '" + definition + "'."
}

// pythonRepr is Python's repr of the printable ASCII string s: single quotes
// unless s holds a single quote and no double quote, with backslashes and the
// chosen quote escaped.
func pythonRepr(s string) string {
	quote := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		quote = `"`
	}

	s = strings.ReplaceAll(s, `\`, `\\`)
	if quote == "'" {
		s = strings.ReplaceAll(s, "'", `\'`)
	}

	return quote + s + quote
}
