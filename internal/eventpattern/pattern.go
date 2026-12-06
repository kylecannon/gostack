// Package eventpattern compiles and matches EventBridge event patterns, after
// LocalStack's localstack/services/events/event_rule_engine.py at 8b9a79f,
// which Lambda's event source mappings filter records with.
//
// Compile refuses a pattern with the reason EventPatternCompiler gives, and
// Match evaluates a compiled pattern on a decoded JSON document as
// EventRuleEngine does: the pattern and the document are flattened to dotted
// keys, a list in the document yields one flattened document per element, and
// a "$or" of two or more alternatives yields one flattened pattern per
// alternative.
//
// Values are decoded with encoding/json into any: a number is a float64, so a
// number compares with another of the same value whether either was written
// as an integer, as Python's == compares int and float.
package eventpattern

import (
	"encoding/json"
	"net/netip"
	"strconv"
	"strings"
)

// errorPrefix starts every reason Compile refuses a pattern with.
const errorPrefix = "Event pattern is not valid. Reason: "

// The operators of a match expression.
const (
	opPrefix           = "prefix"
	opSuffix           = "suffix"
	opEqualsIgnoreCase = "equals-ignore-case"
	opAnythingBut      = "anything-but"
	opWildcard         = "wildcard"
	opExists           = "exists"
	opNumeric          = "numeric"
	opCIDR             = "cidr"
)

// Error is a pattern Compile refused.
type Error struct {
	Reason string
}

func (e *Error) Error() string { return errorPrefix + e.Reason }

// refuse is the error for reason.
func refuse(reason string) error {
	return &Error{Reason: reason}
}

// Pattern is a compiled event pattern. It is read-only once compiled and safe
// for concurrent use.
type Pattern struct {
	root map[string]any
	// flat is the pattern flattened, one map of dotted key to its conditions
	// per "$or" alternative.
	flat []map[string][]any
	// keys are the dotted keys of every alternative, each once.
	keys []string
}

// Compile decodes and validates a pattern written as JSON.
func Compile(src string) (*Pattern, error) {
	var decoded any

	err := json.Unmarshal([]byte(src), &decoded)
	if err != nil {
		return nil, refuse("Filter is not valid JSON")
	}

	root, ok := decoded.(map[string]any)
	if !ok {
		return nil, refuse("Filter is not an object")
	}

	rules, err := aggregate(root)
	if err != nil {
		return nil, err
	}

	for _, list := range rules {
		for _, rule := range list {
			err = validateRule(rule, "")
			if err != nil {
				return nil, err
			}
		}
	}

	p := &Pattern{root: root, flat: flattenPattern(root, []map[string][]any{{}}, "")}

	seen := map[string]bool{}

	for _, alt := range p.flat {
		for key := range alt {
			if !seen[key] {
				seen[key] = true
				p.keys = append(p.keys, key)
			}
		}
	}

	return p, nil
}

// Valid reports whether src is a pattern Compile accepts.
func Valid(src string) bool {
	_, err := Compile(src)

	return err == nil
}

// aggregate collects the lists of rules of a pattern, as aggregate_rules
// does, refusing a value that is neither an object nor a non-empty array.
func aggregate(elements map[string]any) ([][]any, error) {
	var rules [][]any

	for key, value := range elements {
		switch v := value.(type) {
		case map[string]any:
			sub, err := aggregate(v)
			if err != nil {
				return nil, err
			}

			rules = append(rules, sub...)
		case []any:
			if len(v) == 0 {
				return nil, refuse("Empty arrays are not allowed")
			}

			if key != "$or" {
				rules = append(rules, v)

				continue
			}

			for _, alt := range v {
				obj, ok := alt.(map[string]any)
				if !ok {
					return nil, refuse("Only JSON object is allowed in array of $or relationship.")
				}

				sub, err := aggregate(obj)
				if err != nil {
					return nil, err
				}

				rules = append(rules, sub...)
			}
		default:
			return nil, refuse(strconv.Quote(key) + " must be an object or an array")
		}
	}

	return rules, nil
}

// validateRule checks one rule of a list, as _validate_rule does. from is
// "anything-but" inside one.
func validateRule(rule any, from string) error {
	switch r := rule.(type) {
	case nil, string, bool, float64:
		return nil
	case map[string]any:
		if len(r) != 1 {
			return refuse("Only one key allowed in match expression")
		}

		for operator, value := range r {
			return validateOperator(operator, value, from)
		}

		return nil
	default:
		return refuse("Match value must be String, number, true, false, or null")
	}
}

// validateOperator checks a match expression {operator: value}.
func validateOperator(operator string, value any, from string) error {
	switch operator {
	case opPrefix, opSuffix:
		return validateAffix(operator, value, from)
	case opEqualsIgnoreCase:
		if from == opAnythingBut {
			if !strOrStrings(value) {
				return refuse("Inside " + from + "/" + operator + " list, number|start|null|boolean is not supported.")
			}

			return nil
		}

		if _, ok := value.(string); !ok {
			return refuse(operator + " match pattern must be a string")
		}

		return nil
	case opAnythingBut:
		return validateAnythingBut(value)
	case opExists:
		if _, ok := value.(bool); !ok {
			return refuse("exists match pattern must be either true or false.")
		}

		return nil
	case opNumeric:
		return validateNumeric(value)
	case opCIDR:
		return validateCIDR(value)
	case opWildcard:
		if list, ok := value.([]any); ok && from == opAnythingBut {
			for _, v := range list {
				err := validateWildcard(v)
				if err != nil {
					return err
				}
			}

			return nil
		}

		return validateWildcard(value)
	default:
		return refuse("Unrecognized match type " + operator)
	}
}

// validateAffix checks a prefix or suffix expression.
func validateAffix(operator string, value any, from string) error {
	if from == opAnythingBut {
		if _, ok := value.(map[string]any); ok {
			return refuse("Value of " + from + " must be an array or single string/number value.")
		}

		if !strOrStrings(value) {
			return refuse("prefix/suffix match pattern must be a string")
		}

		if empty(value) {
			return refuse("Null prefix/suffix not allowed")
		}

		return nil
	}

	if inner, ok := value.(map[string]any); ok {
		for name := range inner {
			if name != opEqualsIgnoreCase {
				return refuse("Unsupported anything-but pattern: " + name)
			}
		}

		return nil
	}

	if _, ok := value.(string); !ok {
		return refuse(operator + " match pattern must be a string")
	}

	return nil
}

// validateAnythingBut checks an anything-but expression.
func validateAnythingBut(value any) error {
	switch v := value.(type) {
	case nil:
		return refuse("Value of anything-but must be an array or single string/number value.")
	case []any:
		for _, item := range v {
			if item == nil {
				return refuse("Inside anything but list, start|null|boolean is not supported.")
			}

			err := validateRule(item, opAnythingBut)
			if err != nil {
				return err
			}
		}

		return nil
	case map[string]any:
		for name := range v {
			switch name {
			case opPrefix, opEqualsIgnoreCase, opSuffix, opWildcard:
			default:
				return refuse("Unsupported anything-but pattern: " + name)
			}
		}

		return validateRule(value, opAnythingBut)
	default:
		return validateRule(value, opAnythingBut)
	}
}

// numericOperators are the comparisons a numeric expression takes.
var numericOperators = map[string]bool{"<": true, "<=": true, "=": true, ">": true, ">=": true}

// validateNumeric checks a numeric expression, as _validate_numeric_condition
// does.
func validateNumeric(value any) error {
	terms, ok := value.([]any)
	if !ok {
		return refuse("Value of numeric must be an array.")
	}

	if len(terms) == 0 {
		return refuse("Invalid member in numeric match: ]")
	}

	operator, ok := terms[0].(string)
	if !ok {
		return refuse("Invalid member in numeric match: " + pyStr(terms[0]))
	}

	if !numericOperators[operator] {
		return refuse("Unrecognized numeric range operator: " + operator)
	}

	bottom, ok := termNumber(terms, 1)
	if !ok {
		return refuse("Value of " + operatorName(operator) + " must be numeric")
	}

	if len(terms) <= 2 { //nolint:mnd // an operator and its operand
		return nil
	}

	if operator != ">" && operator != ">=" {
		return refuse("Too many elements in numeric expression")
	}

	second, ok := terms[2].(string)
	if !ok {
		return refuse("Bad value in numeric range: " + pyStr(terms[2]))
	}

	if second != "<" && second != "<=" {
		return refuse("Bad numeric range operator: " + second)
	}

	top, ok := termNumber(terms, 3) //nolint:mnd // the second operand
	if !ok {
		return refuse("Value of " + operatorName(second) + " must be numeric")
	}

	if top <= bottom {
		return refuse("Bottom must be less than top")
	}

	if len(terms) > 4 { //nolint:mnd // two operators and their operands
		return refuse("Too many terms in numeric range expression")
	}

	return nil
}

// termNumber is terms[i] as a number, when there is one.
func termNumber(terms []any, i int) (float64, bool) {
	if i >= len(terms) {
		return 0, false
	}

	return number(terms[i])
}

// operatorName names an operator in a message: "=" is "equals".
func operatorName(operator string) string {
	if operator == "=" {
		return "equals"
	}

	return operator
}

// maxWildcards is how many "*" a wildcard expression may hold.
const maxWildcards = 5

// validateWildcard checks a wildcard expression.
func validateWildcard(value any) error {
	s, ok := value.(string)
	if !ok {
		return refuse("wildcard match pattern must be a string")
	}

	if i := strings.Index(s, "**"); i >= 0 {
		return refuse("Consecutive wildcard characters at pos " + strconv.Itoa(i+1))
	}

	if strings.Count(s, "*") > maxWildcards {
		return refuse("Rule is too complex - try using fewer wildcard characters or fewer repeating " +
			"character sequences after a wildcard character")
	}

	return nil
}

// validateCIDR checks a cidr expression.
func validateCIDR(value any) error {
	s, ok := value.(string)
	if !ok {
		return refuse("prefix match pattern must be a string")
	}

	addr, mask, found := strings.Cut(s, "/")
	if !found || strings.Contains(mask, "/") {
		return refuse("Malformed CIDR, one '/' required")
	}

	_, err := strconv.Atoi(strings.TrimSpace(mask))
	if err != nil {
		return refuse("Malformed CIDR, mask bits must be an integer")
	}

	prefix, err := netip.ParsePrefix(s)
	if err != nil || prefix.Masked() != prefix {
		return refuse("Nonstandard IP address: " + addr)
	}

	return nil
}

// strOrStrings reports whether v is a string or an array of strings.
func strOrStrings(v any) bool {
	switch x := v.(type) {
	case string:
		return true
	case []any:
		for _, item := range x {
			if _, ok := item.(string); !ok {
				return false
			}
		}

		return true
	default:
		return false
	}
}

// empty is Python's falsiness for a string or a list.
func empty(v any) bool {
	switch x := v.(type) {
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	default:
		return false
	}
}

// number is v as a number: a JSON number, or a boolean as Python counts one.
func number(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case bool:
		if x {
			return 1, true
		}

		return 0, true
	default:
		return 0, false
	}
}

// pyStr writes a decoded value as Python's str() writes it in a message.
func pyStr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}

		return "False"
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		return x
	default:
		raw, err := json.Marshal(x)
		if err != nil {
			return ""
		}

		return string(raw)
	}
}
