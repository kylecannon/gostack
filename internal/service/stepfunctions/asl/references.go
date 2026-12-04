package asl

import (
	"slices"
	"strings"
)

// VariableReferences maps each state of a definition, nested ones included,
// to the sorted names of the variables it reads: from a path field, a
// payload template's ".$" field or an intrinsic function's arguments. It is
// nil when no state reads one, and when the definition does not parse.
func VariableReferences(definition string) map[string][]string {
	v, err := ParseJSON(definition)
	if err != nil {
		return nil
	}

	root, _ := v.(*Object)
	if root == nil {
		return nil
	}

	refs := map[string][]string{}
	statesReferences(root, refs)

	if len(refs) == 0 {
		return nil
	}

	for name, list := range refs {
		slices.Sort(list)
		refs[name] = slices.Compact(list)
	}

	return refs
}

// statesReferences adds the references of the states of the program o.
func statesReferences(o *Object, refs map[string][]string) {
	v, _ := o.Get("States")

	states, _ := v.(*Object)
	if states == nil {
		return
	}

	for _, name := range states.Keys() {
		st, _ := states.Get(name)
		if so, ok := st.(*Object); ok {
			valueReferences(name, "", so, refs)
		}
	}
}

// valueReferences adds the references v makes, found under key in the state
// name. A program nested in the state has states of its own.
func valueReferences(name, key string, v any, refs map[string][]string) {
	switch t := v.(type) {
	case *Object:
		if key == "ItemProcessor" || key == "Iterator" {
			statesReferences(t, refs)

			return
		}

		for _, k := range t.Keys() {
			if k == "Result" || k == "Comment" {
				continue
			}

			child, _ := t.Get(k)
			valueReferences(name, k, child, refs)
		}
	case []any:
		for _, item := range t {
			if bo, ok := item.(*Object); ok && key == "Branches" {
				statesReferences(bo, refs)

				continue
			}

			valueReferences(name, key, item, refs)
		}
	case string:
		if strings.HasSuffix(key, ".$") || strings.HasSuffix(key, "Path") || key == "Variable" {
			if names := referencedVariables(t); len(names) > 0 {
				refs[name] = append(refs[name], names...)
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
