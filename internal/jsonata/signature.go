package jsonata

import (
	"regexp"
	"strings"
)

// signature is a parsed function signature such as <s-n?:s>, ported from
// signature.js. Arguments are checked by matching the string of their type
// symbols against a regular expression built from the parameters.
type signature struct {
	definition string
	params     []*sigParam
	regex      *regexp.Regexp
}

type sigParam struct {
	regex        string
	typ          string
	array        bool
	context      bool
	contextRegex *regexp.Regexp
	subtype      string
	hasSubtype   bool
}

var arraySignatureMapping = map[string]string{
	"a": "arrays", "b": "booleans", "f": "functions", "n": "numbers", "o": "objects", "s": "strings",
}

func sigError(code string, value any, offset int) *Error {
	e := &Error{Code: code, Value: value}
	e.setPosition(offset)
	return e
}

func findClosingBracket(s string, start int, open, closeCh byte) int {
	depth := 1
	pos := start
	for pos < len(s) {
		pos++
		if pos >= len(s) {
			break
		}
		switch s[pos] {
		case closeCh:
			depth--
			if depth == 0 {
				return pos
			}
		case open:
			depth++
		default:
		}
	}
	return pos
}

// parseSignature parses a signature. A failure carries the offset of the
// fault within the signature as its position.
func parseSignature(sig string) (*signature, *Error) {
	var params []*sigParam
	param := &sigParam{}
	prev := param
	next := func() {
		params = append(params, param)
		prev = param
		param = &sigParam{}
	}
	for pos := 1; pos < len(sig); pos++ {
		symbol := sig[pos]
		if symbol == ':' {
			break
		}
		switch symbol {
		case 's', 'n', 'b', 'l', 'o':
			param.regex = "[" + string(symbol) + "m]"
			param.typ = string(symbol)
			next()
		case 'a':
			param.regex = "[asnblfom]"
			param.typ = "a"
			param.array = true
			next()
		case 'f':
			param.regex = "f"
			param.typ = "f"
			next()
		case 'j':
			param.regex = "[asnblom]"
			param.typ = "j"
			next()
		case 'x':
			param.regex = "[asnblfom]"
			param.typ = "x"
			next()
		case '-':
			prev.context = true
			// Before the first parameter, prev is a placeholder that never
			// joins params, so a pattern that does not compile is harmless:
			// the full signature pattern below is the one that counts.
			prev.contextRegex, _ = regexp.Compile(prev.regex)
			prev.regex += "?"
		case '?', '+':
			prev.regex += string(symbol)
		case '(':
			end := findClosingBracket(sig, pos, '(', ')')
			choice := sig[pos+1 : min(end, len(sig))]
			if strings.Contains(choice, "<") {
				return nil, sigError("S0402", choice, pos)
			}
			param.regex = "[" + choice + "m]"
			param.typ = "(" + choice + ")"
			pos = end
			next()
		case '<':
			if prev.typ != "a" && prev.typ != "f" {
				var v any
				if prev.typ != "" {
					v = prev.typ
				}
				return nil, sigError("S0401", v, pos)
			}
			end := findClosingBracket(sig, pos, '<', '>')
			prev.subtype = sig[pos+1 : min(end, len(sig))]
			prev.hasSubtype = true
			pos = end
		default:
		}
	}
	var b strings.Builder
	b.WriteString("^")
	for _, p := range params {
		b.WriteString("(" + p.regex + ")")
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, sigError("S0401", sig, 0)
	}
	return &signature{definition: sig, params: params, regex: re}, nil
}

// validate checks args against the signature and returns them with the
// context filled in for a '-' parameter and single values wrapped for an
// array parameter. Checking an array's items counts as work for st.
func (s *signature) validate(st *evalState, args []any, context any) ([]any, error) {
	symbols := make([]byte, len(args))
	for i, a := range args {
		symbols[i] = typeSymbol(a)
	}
	supplied := string(symbols)
	m := s.regex.FindStringSubmatch(supplied)
	if m == nil {
		return nil, s.validationError(args, supplied)
	}
	validated := make([]any, 0, len(args)+1)
	argIndex := 0
	for i, p := range s.params {
		match := m[i+1]
		if match == "" {
			if p.context && p.contextRegex != nil {
				if !p.contextRegex.MatchString(string(typeSymbol(context))) {
					return nil, &Error{Code: "T0411", Value: context, Index: float64(argIndex + 1)}
				}
				validated = append(validated, context)
			} else {
				validated = append(validated, argAt(args, argIndex))
				argIndex++
			}
			continue
		}
		for k := range len(match) {
			single := match[k]
			arg := argAt(args, argIndex)
			if p.typ == "a" {
				if single == 'm' {
					arg = nil
				} else {
					ok := true
					if p.hasSubtype {
						if single != 'a' && match != p.subtype {
							ok = false
						} else if single == 'a' {
							if arr, _ := arg.(*Array); arr != nil && len(arr.Items) > 0 {
								err := st.work(len(arr.Items))
								if err != nil {
									return nil, err
								}
								itemType := typeSymbol(arr.Items[0])
								if p.subtype == "" || itemType != p.subtype[0] {
									ok = false
								} else {
									for _, it := range arr.Items {
										if typeSymbol(it) != itemType {
											ok = false
											break
										}
									}
								}
							}
						}
					}
					if !ok {
						index := float64(argIndex + 1)
						return nil, &Error{Code: "T0412", Value: arg, Index: index, Type: arraySignatureMapping[p.subtype]}
					}
					if single != 'a' {
						arg = &Array{Items: []any{arg}}
					}
				}
			}
			validated = append(validated, arg)
			argIndex++
		}
	}
	return validated, nil
}

func argAt(args []any, i int) any {
	if i < len(args) {
		return args[i]
	}
	return nil
}

func (s *signature) validationError(args []any, supplied string) *Error {
	var pattern strings.Builder
	pattern.WriteString("^")
	goodTo := 0
	for _, p := range s.params {
		pattern.WriteString(p.regex)
		re, err := regexp.Compile(pattern.String())
		if err != nil {
			break
		}
		loc := re.FindStringIndex(supplied)
		if loc == nil {
			break
		}
		goodTo = loc[1]
	}
	return &Error{Code: "T0410", Value: argAt(args, goodTo), Index: float64(goodTo + 1)}
}
