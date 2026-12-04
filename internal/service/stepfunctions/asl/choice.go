package asl

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// noSuchVariable is a choice rule Variable that found nothing: IsPresent is
// false for it, and every comparison fails.
type noSuchVariable struct{}

// Operators named more than once.
const (
	opIsPresent     = "IsPresent"
	opBooleanEquals = "BooleanEquals"
)

// evalRule reports whether rule r holds for the input in s.
func (s *scope) evalRule(r *choiceRule) (bool, error) {
	switch r.op {
	case "And":
		for _, sub := range r.rules {
			ok, err := s.evalRule(sub)
			if err != nil || !ok {
				return false, err
			}
		}

		return true, nil
	case "Or":
		for _, sub := range r.rules {
			ok, err := s.evalRule(sub)
			if err != nil || ok {
				return ok, err
			}
		}

		return false, nil
	case "Not":
		if len(r.rules) != 1 {
			return false, nil
		}

		ok, err := s.evalRule(r.rules[0])

		return !ok, err
	}

	variable, err := s.sample(r.variable)
	if err != nil {
		variable = noSuchVariable{}
	}

	return s.compare(r.op, variable, r.value)
}

// compare applies a comparison operator to a rule's variable and value. A
// *Path operator takes its value from the input first.
func (s *scope) compare(op string, variable, value any) (bool, error) {
	if base, ok := strings.CutSuffix(op, "Path"); ok && op != opIsPresent {
		p, _ := value.(string)

		var (
			v   any
			err error
		)

		if len(p) > 1 && p[0] == '$' && isVariableByte(p[1]) {
			v, err = s.variable(p)
		} else {
			v, err = extractJSON(p, s.input)
		}

		if err != nil {
			return false, err
		}

		if _, isBool := v.(bool); base == opBooleanEquals && !isBool {
			return false, typeError("Expected type bool, but got '" + pyStr(v) + "' from path '" + p + "'.")
		}

		op, value = base, v
	}

	switch {
	case op == opBooleanEquals:
		b, ok := variable.(bool)

		return ok && b == value, nil
	case strings.HasPrefix(op, "Numeric"):
		return compareNumeric(op, variable, value)
	case op == "StringMatches":
		a, ok := variable.(string)
		p, _ := value.(string)

		return ok && fnmatch(a, p), nil
	case strings.HasPrefix(op, "String"):
		return compareString(op, variable, value)
	case strings.HasPrefix(op, "Timestamp"):
		return compareTimestamp(op, variable, value)
	case strings.HasPrefix(op, "Is"):
		want, _ := value.(bool)

		return isType(op, variable) == want, nil
	default:
		return false, nil
	}
}

func compareNumeric(op string, variable, value any) (bool, error) {
	if isBool(variable) {
		return false, nil
	}

	a, ok := toFloat(variable)
	if !ok {
		return false, nil
	}

	if op == "NumericEquals" {
		return pyEqual(variable, value), nil
	}

	b, ok := toFloat(value)
	if !ok {
		return false, typeError("'" + opSymbol(op) + "' not supported between instances of '" +
			pyTypeShort(variable) + "' and '" + pyTypeShort(value) + "'")
	}

	return ordered(op, cmpFloat(a, b)), nil
}

func compareString(op string, variable, value any) (bool, error) {
	a, ok := variable.(string)
	if !ok {
		return false, nil
	}

	if op == "StringEquals" {
		return pyEqual(a, value), nil
	}

	b, ok := value.(string)
	if !ok {
		return false, typeError("'" + opSymbol(op) + "' not supported between instances of 'str' and '" +
			pyTypeShort(value) + "'")
	}

	return ordered(op, strings.Compare(a, b)), nil
}

func compareTimestamp(op string, variable, value any) (bool, error) {
	a, ok := variable.(string)
	if !ok {
		return false, nil
	}

	ta, ok := parseTimestamp(a)
	if !ok {
		return false, nil
	}

	b, _ := value.(string)

	tb, ok := parseTimestamp(b)
	if !ok {
		if op == "TimestampEquals" {
			return false, nil
		}

		return false, typeError("'" + opSymbol(op) + "' not supported between instances of " +
			"'datetime.datetime' and 'NoneType'")
	}

	return ordered(op, ta.Compare(tb)), nil
}

// isType reports whether variable is what an Is* operator asks about.
func isType(op string, variable any) bool {
	switch op {
	case "IsNull":
		return variable == nil
	case "IsBoolean":
		return isBool(variable)
	case "IsNumeric":
		_, num := toFloat(variable)

		return num
	case "IsString":
		_, str := variable.(string)

		return str
	case opIsPresent:
		_, missing := variable.(noSuchVariable)

		return !missing
	case "IsTimestamp":
		a, ok := variable.(string)
		if ok {
			_, ok = parseTimestamp(a)
		}

		return ok
	default:
		return false
	}
}

func cmpFloat(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}

	return 0
}

// ordered applies the ordering an operator names to the result of a
// comparison.
func ordered(op string, c int) bool {
	switch {
	case strings.HasSuffix(op, "GreaterThanEquals"):
		return c >= 0
	case strings.HasSuffix(op, "GreaterThan"):
		return c > 0
	case strings.HasSuffix(op, "LessThanEquals"):
		return c <= 0
	case strings.HasSuffix(op, "LessThan"):
		return c < 0
	}

	return c == 0
}

func opSymbol(op string) string {
	switch {
	case strings.HasSuffix(op, "GreaterThanEquals"):
		return ">="
	case strings.HasSuffix(op, "GreaterThan"):
		return ">"
	case strings.HasSuffix(op, "LessThanEquals"):
		return "<="
	}

	return "<"
}

func pyTypeShort(v any) string {
	t := pyTypeName(v)

	return strings.TrimSuffix(strings.TrimPrefix(t, "<class '"), "'>")
}

var timestampForm = regexp.MustCompile(`^(\d{4})-(\d{1,2})-(\d{1,2})T(\d{1,2}):(\d{1,2}):(\d{1,2})Z$`)

// parseTimestamp reads s as Python's strptime with "%Y-%m-%dT%H:%M:%SZ".
func parseTimestamp(s string) (time.Time, bool) {
	m := timestampForm.FindStringSubmatch(s)
	if m == nil {
		return time.Time{}, false
	}

	var n [6]int
	for i := range n {
		n[i], _ = strconv.Atoi(m[i+1])
	}

	t := time.Date(n[0], time.Month(n[1]), n[2], n[3], n[4], n[5], 0, time.UTC)
	if t.Year() != n[0] || int(t.Month()) != n[1] || t.Day() != n[2] || t.Hour() != n[3] || t.Minute() != n[4] ||
		t.Second() != n[5] {
		return time.Time{}, false
	}

	return t, true
}
