package eventpattern

import (
	"maps"
	"net/netip"
	"regexp"
	"strings"
)

// Match reports whether a decoded JSON document matches the pattern. A
// document that is not an object matches nothing, and a nil or empty pattern
// matches every object.
func (p *Pattern) Match(event any) bool {
	doc, ok := event.(map[string]any)
	if !ok {
		return false
	}

	if p == nil || len(p.root) == 0 {
		return true
	}

	flat := p.flattenPayload(doc, []map[string]any{{}}, "")

	for _, alt := range p.flat {
		if matchAlternative(alt, flat) {
			return true
		}
	}

	return false
}

// matchAlternative reports whether every key of one flattened pattern has a
// condition that some flattened document meets.
func matchAlternative(alt map[string][]any, flat []map[string]any) bool {
	for key, conds := range alt {
		if !anyMeets(key, conds, flat) {
			return false
		}
	}

	return true
}

// anyMeets reports whether some condition holds for key in some flattened
// document.
func anyMeets(key string, conds []any, flat []map[string]any) bool {
	for _, cond := range conds {
		for _, doc := range flat {
			value, exists := doc[key]
			if evaluate(value, cond, exists) {
				return true
			}
		}
	}

	return false
}

// flattenPattern flattens a pattern to dotted keys, one map per "$or"
// alternative, as flatten_pattern does.
func flattenPattern(obj map[string]any, array []map[string][]any, parent string) []map[string][]any {
	for key, value := range obj {
		if alts, ok := value.([]any); ok && key == "$or" && len(alts) > 1 {
			out := make([]map[string][]any, 0, len(alts)*len(array))

			for _, alt := range alts {
				sub, _ := alt.(map[string]any)
				out = append(out, flattenPattern(sub, array, parent)...)
			}

			array = out

			continue
		}

		full := joinKey(parent, key)

		if nested, ok := value.(map[string]any); ok {
			array = flattenPattern(nested, array, full)

			continue
		}

		conds, _ := value.([]any)
		out := make([]map[string][]any, 0, len(array))

		for _, item := range array {
			next := maps.Clone(item)
			next[full] = conds
			out = append(out, next)
		}

		array = out
	}

	return array
}

// flattenPayload flattens the parts of a document the pattern names to dotted
// keys, one map per combination of list elements, as flatten_payload does.
func (p *Pattern) flattenPayload(obj any, array []map[string]any, parent string) []map[string]any {
	switch v := obj.(type) {
	case map[string]any:
		for key, value := range v {
			full := joinKey(parent, key)
			if p.named(full) {
				array = p.flattenPayload(value, array, full)
			}
		}

		return array
	case []any:
		if len(v) == 0 {
			return array
		}

		var out []map[string]any
		for _, item := range v {
			out = append(out, p.flattenPayload(item, array, parent)...)
		}

		return out
	default:
		out := make([]map[string]any, 0, len(array))

		for _, item := range array {
			next := maps.Clone(item)
			next[parent] = v
			out = append(out, next)
		}

		return out
	}
}

// named reports whether some key of the pattern starts with key.
func (p *Pattern) named(key string) bool {
	for _, k := range p.keys {
		if strings.HasPrefix(k, key) {
			return true
		}
	}

	return false
}

// joinKey is parent.key, or key at the top.
func joinKey(parent, key string) string {
	if parent == "" {
		return key
	}

	return parent + "." + key
}

// evaluate decides one condition for a value, as _evaluate_condition does.
// exists is whether the document holds the key at all.
func evaluate(value, cond any, exists bool) bool {
	expr, ok := cond.(map[string]any)
	if !ok {
		return exists && pyEqual(value, cond)
	}

	if mustExist, ok := expr[opExists]; ok && mustExist != nil {
		b, _ := mustExist.(bool)

		return b == exists
	}

	if but, ok := expr[opAnythingBut]; ok && but != nil {
		return exists && anythingBut(but, value)
	}

	if value == nil {
		return false
	}

	for operator, operand := range expr {
		if operand == nil {
			continue
		}

		return evaluateOperator(operator, operand, value)
	}

	return false
}

// evaluateOperator decides a match expression other than exists and
// anything-but.
func evaluateOperator(operator string, operand, value any) bool {
	switch operator {
	case opPrefix, opSuffix:
		match := hasPrefix
		if operator == opSuffix {
			match = hasSuffix
		}

		if inner, ok := operand.(map[string]any); ok {
			ignoreCase, ok := inner[opEqualsIgnoreCase].(string)
			s, isStr := value.(string)

			return ok && isStr && match(strings.ToLower(ignoreCase), strings.ToLower(s))
		}

		s, _ := operand.(string)

		return match(s, value)
	case opEqualsIgnoreCase:
		s, _ := operand.(string)

		return equalIgnoreCase(s, value)
	case opNumeric:
		terms, _ := operand.([]any)

		return len(terms) > 0 && matchNumeric(terms, value)
	case opCIDR:
		s, _ := operand.(string)

		return s != "" && inNetwork(s, value)
	case opWildcard:
		s, _ := operand.(string)

		return matchWildcard(s, value)
	default:
		return false
	}
}

// anythingBut decides an anything-but expression for a value the document
// holds.
func anythingBut(but, value any) bool {
	switch b := but.(type) {
	case map[string]any:
		var (
			pred func(string, any) bool
			cond any
		)

		switch {
		case b[opPrefix] != nil:
			pred, cond = hasPrefix, b[opPrefix]
		case b[opSuffix] != nil:
			pred, cond = hasSuffix, b[opSuffix]
		case b[opEqualsIgnoreCase] != nil:
			pred, cond = equalIgnoreCase, b[opEqualsIgnoreCase]
		case b[opWildcard] != nil:
			pred, cond = matchWildcard, b[opWildcard]
		default:
			return false
		}

		return noneMatch(pred, cond, value)
	case []any:
		for _, item := range b {
			if pyEqual(value, item) {
				return false
			}
		}

		return true
	default:
		return !pyEqual(value, b)
	}
}

// noneMatch reports whether pred refuses value for the one condition, or for
// every condition of a list.
func noneMatch(pred func(string, any) bool, cond, value any) bool {
	switch c := cond.(type) {
	case string:
		return !pred(c, value)
	case []any:
		for _, item := range c {
			s, _ := item.(string)
			if pred(s, value) {
				return false
			}
		}

		return true
	default:
		return false
	}
}

func hasPrefix(cond string, value any) bool {
	s, ok := value.(string)

	return ok && strings.HasPrefix(s, cond)
}

func hasSuffix(cond string, value any) bool {
	s, ok := value.(string)

	return ok && strings.HasSuffix(s, cond)
}

func equalIgnoreCase(cond string, value any) bool {
	s, ok := value.(string)

	return ok && strings.EqualFold(cond, s)
}

// matchWildcard matches as LocalStack does: each "*" stands for one or more
// characters.
func matchWildcard(cond string, value any) bool {
	s, ok := value.(string)
	if !ok {
		return false
	}

	re, err := regexp.Compile("^" + strings.ReplaceAll(regexp.QuoteMeta(cond), `\*`, ".+") + "$")
	if err != nil {
		return false
	}

	return re.MatchString(s)
}

// inNetwork reports whether value is an address inside the network cidr.
func inNetwork(cidr string, value any) bool {
	s, ok := value.(string)
	if !ok {
		return false
	}

	addr, err := netip.ParseAddr(s)
	if err != nil {
		return false
	}

	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return false
	}

	return prefix.Contains(addr)
}

// matchNumeric decides a numeric expression for a value, which must be a
// number.
func matchNumeric(terms []any, value any) bool {
	x, ok := number(value)
	if !ok {
		return false
	}

	for i := 0; i+1 < len(terms); i += 2 {
		operator, _ := terms[i].(string)

		operand, ok := number(terms[i+1])
		if !ok || !compare(x, operator, operand) {
			return false
		}
	}

	return true
}

// compare applies one numeric operator.
func compare(x float64, operator string, operand float64) bool {
	switch operator {
	case "=":
		return x == operand
	case ">":
		return x > operand
	case "<":
		return x < operand
	case ">=":
		return x >= operand
	case "<=":
		return x <= operand
	default:
		return true
	}
}

// pyEqual is Python's == on decoded JSON scalars: numbers and booleans compare
// by value, everything else by type and value.
func pyEqual(a, b any) bool {
	if x, ok := number(a); ok {
		y, ok := number(b)

		return ok && x == y
	}

	switch x := a.(type) {
	case nil:
		return b == nil
	case string:
		y, ok := b.(string)

		return ok && x == y
	default:
		return false
	}
}
