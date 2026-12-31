package asl

import (
	"slices"
	"strings"
)

// VariableReferences maps each state of a definition, nested ones included,
// to the sorted names of the variables it reads: from a path field, a
// payload template's ".$" field or an intrinsic function's arguments. What a
// JSONata expression reads is left out, as AWS leaves it out. It is nil when
// no state reads one, and when the definition does not parse. A
// definition whose text cannot spell a reference is not parsed.
func VariableReferences(definition string) map[string][]string {
	if !maySpellReference(definition) {
		return nil
	}

	return parsedReferences(definition)
}

// maySpellReference is false when no string in definition can read a
// variable. A reference is a $ followed by a variable byte, and in JSON text
// only a \u escape can spell either of them other than as themselves.
func maySpellReference(definition string) bool {
	if strings.Contains(definition, `\u`) {
		return true
	}

	for rest := definition; ; {
		i := strings.IndexByte(rest, '$')
		if i < 0 {
			return false
		}

		if i+1 < len(rest) && isVariableByte(rest[i+1]) {
			return true
		}

		rest = rest[i+1:]
	}
}

// parsedReferences is VariableReferences, parsing definition whatever its
// text.
func parsedReferences(definition string) map[string][]string {
	v, err := ParseJSON(definition)
	if err != nil {
		return nil
	}

	root, _ := v.(*Object)
	if root == nil {
		return nil
	}

	refs := map[string][]string{}
	references{top: languageOf(root, JSONPath), refs: refs}.states(root)

	if len(refs) == 0 {
		return nil
	}

	for name, list := range refs {
		slices.Sort(list)
		refs[name] = slices.Compact(list)
	}

	return refs
}

// references gathers the references of a definition whose states default to
// the query language top.
type references struct {
	top  string
	refs map[string][]string
}

// states adds the references of the states of the program o. AWS reports none
// for a JSONata state, whose nested programs may still hold JSONPath ones.
func (r references) states(o *Object) {
	v, _ := o.Get("States")

	states, _ := v.(*Object)
	if states == nil {
		return
	}

	for _, name := range states.Keys() {
		so, ok := states.Value(name).(*Object)

		switch {
		case !ok:
		case languageOf(so, r.top) == JSONata:
			for _, k := range []string{fieldItemProcessor, fieldIterator, fieldBranches} {
				r.value(name, k, so.Value(k))
			}
		default:
			r.value(name, "", so)
		}
	}
}

// value adds the references v makes, found under key in the state name. A
// program nested in the state has states of its own.
func (r references) value(name, key string, v any) {
	switch t := v.(type) {
	case *Object:
		if key == fieldItemProcessor || key == fieldIterator {
			r.states(t)

			return
		}

		for _, k := range t.Keys() {
			if k == "Result" || k == "Comment" {
				continue
			}

			child, _ := t.Get(k)
			r.value(name, k, child)
		}
	case []any:
		for _, item := range t {
			if bo, ok := item.(*Object); ok && key == fieldBranches {
				r.states(bo)

				continue
			}

			r.value(name, key, item)
		}
	case string:
		if strings.HasSuffix(key, ".$") || strings.HasSuffix(key, "Path") || key == "Variable" {
			if names := referencedVariables(t); len(names) > 0 {
				r.refs[name] = append(r.refs[name], names...)
			}
		}
	default:
	}
}

// referencedVariables are the variables a path or an intrinsic function
// reads: each $name outside a quoted argument, without what follows it.
func referencedVariables(expr string) []string {
	if !strings.HasPrefix(expr, "States.") {
		if name := variableAt(expr, 0); name != "" {
			return []string{name}
		}

		return nil
	}

	var names []string

	for i := 0; i < len(expr); i++ {
		switch expr[i] {
		case '\'':
			for i++; i < len(expr) && expr[i] != '\''; i++ {
				if expr[i] == '\\' {
					i++
				}
			}
		case '$':
			if name := variableAt(expr, i); name != "" {
				names = append(names, name)
				i += len(name)
			}
		default:
		}
	}

	return names
}

// variableAt is the name of the variable whose reference starts at expr[i],
// "" when no variable's does: $ followed by a letter, a digit or _.
func variableAt(expr string, i int) string {
	if i >= len(expr) || expr[i] != '$' {
		return ""
	}

	end := i + 1
	for end < len(expr) && isVariableByte(expr[end]) {
		end++
	}

	return expr[i+1 : end]
}

func isVariableByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
