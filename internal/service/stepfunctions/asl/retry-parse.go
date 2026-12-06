package asl

import (
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// retryFault is the ValueError LocalStack raises building the first retrier
// of state with a field out of its bounds, or "". Unbounded retry fields
// would let a retry loop run without ever waiting. A number the parser
// refuses never gets here: retryParseFaults reports it first.
func retryFault(state map[string]any) string {
	retry, _ := state["Retry"].([]any)

	for _, r := range retry {
		retrier, _ := r.(map[string]any)

		for _, l := range retryLimits {
			n, ok := retrier[l.field].(float64)
			if ok && (n < l.min || n > l.max) {
				return fmt.Sprintf(l.message, pyNumber(n))
			}
		}

		if rate, ok := retrier["BackoffRate"].(float64); ok && rate < 1 {
			return "The value of BackoffRate MUST be greater than or equal to 1.0, got '" + pyFloat(rate) + "'."
		}
	}

	return ""
}

// retryIntFields are the retrier fields LocalStack's grammar types as INT.
var retryIntFields = []string{"IntervalSeconds", "MaxAttempts", "MaxDelaySeconds"}

// textScope is an object or an array a definition is inside, for retryParseFaults.
type textScope struct {
	object    bool
	key       string
	expectKey bool
}

// retryParseFaults finds the INT fields of the retriers of definition whose
// number the lexer reads as a NUMBER: one with a sign, a fraction or an
// exponent. The parser refuses each, naming the token as written and where it
// starts. They come in the order of the text, as LocalStack lists them.
func retryParseFaults(definition string) []string {
	dec := jsontext.NewDecoder(strings.NewReader(definition), jsontext.AllowDuplicateNames(true))

	var (
		stack  []*textScope
		faults []string
	)

	for {
		tok, err := dec.ReadToken()
		if err != nil {
			return faults
		}

		switch kind := tok.Kind(); {
		case kind == '}' || kind == ']':
			stack = stack[:len(stack)-1]
			settle(stack)
		case expectsKey(stack):
			stack[len(stack)-1].key = tok.String()
			stack[len(stack)-1].expectKey = false
		case kind == '{' || kind == '[':
			stack = append(stack, &textScope{object: kind == '{', expectKey: kind == '{'})
		default:
			if kind == '0' {
				if fault := retryNumberFault(stack, tok.String(), definition, int(dec.InputOffset())); fault != "" {
					faults = append(faults, fault)
				}
			}

			settle(stack)
		}
	}
}

// expectsKey reports whether the next token is a member name.
func expectsKey(stack []*textScope) bool {
	return len(stack) > 0 && stack[len(stack)-1].expectKey
}

// settle ends a value of the innermost textScope: an object then wants a name.
func settle(stack []*textScope) {
	if len(stack) > 0 && stack[len(stack)-1].object {
		stack[len(stack)-1].expectKey = true
	}
}

// retryNumberFault is the parser's message for the number text that ends at
// offset, when it is an INT field of a retrier that is not an INT, or "". A
// retrier sits at States.<name>.Retry[n].
func retryNumberFault(stack []*textScope, text, definition string, offset int) string {
	n := len(stack)
	if n < 5 || !stack[n-1].object || !slices.Contains(retryIntFields, stack[n-1].key) ||
		stack[n-2].object || stack[n-3].key != "Retry" || stack[n-5].key != "States" ||
		!strings.ContainsAny(text, "-.eE") {
		return ""
	}

	before := definition[:offset-len(text)]
	line := 1 + strings.Count(before, "\n")
	column := len([]rune(before[strings.LastIndex(before, "\n")+1:]))

	return "line " + strconv.Itoa(line) + ":" + strconv.Itoa(column) + ", at " + text +
		", mismatched input '" + text + "' expecting INT"
}

// parserErrorMessage is the InvalidDefinition message of LocalStack's parser
// refusing faults: the one error as it is, several as the Python list that
// holds them.
func parserErrorMessage(faults []string) string {
	if len(faults) == 1 {
		return "ASLParserException " + faults[0]
	}

	quoted := make([]string, len(faults))
	for i, f := range faults {
		quoted[i] = `"` + f + `"`
	}

	return "ASLParserException [" + strings.Join(quoted, ", ") + "]"
}
