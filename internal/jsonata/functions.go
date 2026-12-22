package jsonata

import (
	"encoding/base64"
	"errors"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// The function library, ported from functions.js. Each builtin takes its
// arguments after signature validation; nil is undefined.

type builtinDef struct {
	name   string
	sig    string
	params string // the JavaScript implementation's parameter list
	arity  int    // its length property; -1 means the number of params
	fn     func(c *callCtx, args []any) (any, error)
}

func newBuiltins() map[string]any {
	defs := []builtinDef{
		{"sum", "<a<n>:n>", "args", -1, fnSum},
		{"count", "<a:n>", "args", -1, fnCount},
		{"max", "<a<n>:n>", "args", -1, fnMax},
		{"min", "<a<n>:n>", "args", -1, fnMin},
		{"average", "<a<n>:n>", "args", -1, fnAverage},
		{"string", "<x-b?:s>", "arg, prettify = false", 1, fnString},
		{"substring", "<s-nn?:s>", "str, start, length", -1, fnSubstring},
		{"substringBefore", "<s-s:s>", "str, chars", -1, fnSubstringBefore},
		{"substringAfter", "<s-s:s>", "str, chars", -1, fnSubstringAfter},
		{"lowercase", "<s-:s>", "str", -1, fnLowercase},
		{"uppercase", "<s-:s>", "str", -1, fnUppercase},
		{"length", "<s-:n>", "str", -1, fnLength},
		{"trim", "<s-:s>", "str", -1, fnTrim},
		{"pad", "<s-ns?:s>", "str, width, char", -1, fnPad},
		{"match", "<s-f<s:o>n?:a<o>>", "str, regex, limit", -1, fnMatch},
		{"contains", "<s-(sf):b>", "str, token", -1, fnContains},
		{"replace", "<s-(sf)(sf)n?:s>", "str, pattern, replacement, limit", -1, fnReplace},
		{"split", "<s-(sf)n?:a<s>>", "str, separator, limit", -1, fnSplit},
		{"join", "<a<s>s?:s>", "strs, separator", -1, fnJoin},
		{"formatNumber", "<n-so?:s>", "value, picture, options", -1, fnFormatNumber},
		{"formatBase", "<n-n?:s>", "value, radix", -1, fnFormatBase},
		{"formatInteger", "<n-s:s>", "value, picture", -1, fnFormatInteger},
		{"parseInteger", "<s-s:n>", "value, picture", -1, fnParseInteger},
		{"number", "<(nsb)-:n>", "arg", -1, fnNumber},
		{"floor", "<n-:n>", "arg", -1, mathFn(math.Floor)},
		{"ceil", "<n-:n>", "arg", -1, mathFn(math.Ceil)},
		{"round", "<n-n?:n>", "arg, precision", -1, fnRound},
		{"abs", "<n-:n>", "arg", -1, mathFn(math.Abs)},
		{"sqrt", "<n-:n>", "arg", -1, fnSqrt},
		{"power", "<n-n:n>", "arg, exp", -1, fnPower},
		{"random", "<:n>", "", -1, fnRandom},
		{"boolean", "<x-:b>", "arg", -1, fnBoolean},
		{"not", "<x-:b>", "arg", -1, fnNot},
		{"map", "<af>", "arr, func", -1, fnMap},
		{"zip", "<a+>", "", -1, fnZip},
		{"filter", "<af>", "arr, func", -1, fnFilter},
		{"single", "<af?>", "arr, func", -1, fnSingle},
		{"reduce", "<afj?:j>", "sequence, func, init", -1, fnFoldLeft},
		{"sift", "<o-f?:o>", "arg, func", -1, fnSift},
		{"keys", "<x-:a<s>>", "arg", -1, fnKeys},
		{"lookup", "<x-s:x>", "input, key", -1, fnLookup},
		{"append", "<xx:a>", "arg1, arg2", -1, fnAppend},
		{"exists", "<x:b>", "arg", -1, fnExists},
		{"spread", "<x-:a<o>>", "arg", -1, fnSpread},
		{"merge", "<a<o>:o>", "arg", -1, fnMerge},
		{"reverse", "<a:a>", "arr", -1, fnReverse},
		{"each", "<o-f:a>", "obj, func", -1, fnEach},
		{"error", "<s?:x>", "message", -1, fnError},
		{"assert", "<bs?:x>", "condition, message", -1, fnAssert},
		{"type", "<x:s>", "value", -1, fnType},
		{"sort", "<af?:a>", "arr, comparator", -1, fnSort},
		{"shuffle", "<a:a>", "arr", -1, fnShuffle},
		{"distinct", "<x:x>", "arr", -1, fnDistinct},
		{"base64encode", "<s-:s>", "str", -1, fnBase64Encode},
		{"base64decode", "<s-:s>", "str", -1, fnBase64Decode},
		{"encodeUrlComponent", "<s-:s>", "str", -1, urlFn("encodeUrlComponent", encodeURIComponentSafe)},
		{"encodeUrl", "<s-:s>", "str", -1, urlFn("encodeUrl", encodeURISafe)},
		{"decodeUrlComponent", "<s-:s>", "str", -1, urlFn("decodeUrlComponent", decodeURIComponent)},
		{"decodeUrl", "<s-:s>", "str", -1, urlFn("decodeUrl", decodeURI)},
		{"eval", "<sx?:x>", "expr, focus", -1, fnEval},
		{"toMillis", "<s-s?:n>", "timestamp, picture", -1, fnToMillis},
		{"fromMillis", "<n-s?s?:s>", "millis, picture, timezone", -1, fnFromMillis},
		{"clone", "<(oa)-:o>", "arg", -1, fnClone},
		{"now", "<s?s?:s>", "picture, timezone", -1, fnNow},
		{"millis", "<:n>", "", -1, fnMillis},
	}
	out := make(map[string]any, len(defs))
	for _, d := range defs {
		out[d.name] = newNative(d)
	}
	return out
}

func newNative(d builtinDef) *native {
	var params []string
	if d.params != "" {
		params = strings.Split(d.params, ",")
	} else {
		params = []string{""}
	}
	arity := d.arity
	if arity < 0 {
		arity = 0
		if d.params != "" {
			arity = len(params)
		}
	}
	return &native{name: d.name, arity: arity, params: params, sig: mustSignature(d.sig), fn: d.fn}
}

func arg(args []any, i int) any { return argAt(args, i) }

func numArg(args []any, i int) (float64, bool) {
	f, ok := argAt(args, i).(float64)
	return f, ok
}

func strArg(args []any, i int) (string, bool) {
	s, ok := argAt(args, i).(string)
	return s, ok
}

func arrayArg(args []any) *Array {
	a, _ := argAt(args, 0).(*Array)
	return a
}

func fnSum(c *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil {
		return nil, nil
	}
	err := c.env.state.work(len(a.Items))
	if err != nil {
		return nil, err
	}
	total := 0.0
	for _, v := range a.Items {
		f, _ := v.(float64)
		total += f
	}
	return total, nil
}

func fnCount(_ *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil {
		return 0.0, nil
	}
	return float64(len(a.Items)), nil
}

func fnMax(c *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil || len(a.Items) == 0 {
		return nil, nil
	}
	err := c.env.state.work(len(a.Items))
	if err != nil {
		return nil, err
	}
	m := math.Inf(-1)
	for _, v := range a.Items {
		f, _ := v.(float64)
		m = math.Max(m, f)
	}
	return m, nil
}

func fnMin(c *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil || len(a.Items) == 0 {
		return nil, nil
	}
	err := c.env.state.work(len(a.Items))
	if err != nil {
		return nil, err
	}
	m := math.Inf(1)
	for _, v := range a.Items {
		f, _ := v.(float64)
		m = math.Min(m, f)
	}
	return m, nil
}

func fnAverage(c *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil || len(a.Items) == 0 {
		return nil, nil
	}
	err := c.env.state.work(len(a.Items))
	if err != nil {
		return nil, err
	}
	total := 0.0
	for _, v := range a.Items {
		f, _ := v.(float64)
		total += f
	}
	return total / float64(len(a.Items)), nil
}

// stringValue is $string without the undefined case. The JSON it writes is
// held to the evaluation's MaxLength.
func stringValue(st *evalState, v any, pretty bool) (string, error) {
	switch t := v.(type) {
	case string:
		return t, nil
	case *lambda, *native, *goFunc:
		return "", nil
	case float64:
		if math.IsInf(t, 0) || math.IsNaN(t) {
			return "", &Error{Code: "D3001", Value: t}
		}
	case *Array:
		if t.outerWrapper && len(t.Items) > 0 {
			v = t.Items[0]
		}
	default:
	}
	return stringifyIn(st, v, pretty, st.stringLimit())
}

func fnString(c *callCtx, args []any) (any, error) {
	v := arg(args, 0)
	if v == nil {
		return nil, nil
	}
	pretty, _ := arg(args, 1).(bool)
	return stringValue(c.env.state, v, pretty)
}

// jsSliceIndex is the index String.prototype.slice and Array.prototype.slice
// make of a relative position.
func jsSliceIndex(rel float64, length int) int {
	if math.IsNaN(rel) {
		return 0
	}
	rel = math.Trunc(rel)
	if rel < 0 {
		return int(math.Max(float64(length)+rel, 0))
	}
	return int(math.Min(rel, float64(length)))
}

// codePoints is the byte offset of each code point in s, as
// Array.from(str) splits it, plus one past the end. A WTF-8 surrogate is
// one code point.
func codePoints(s string) []int {
	offsets := make([]int, 0, len(s)+1)
	for i := 0; i < len(s); {
		offsets = append(offsets, i)
		switch {
		case s[i] < utf8.RuneSelf:
			i++
		case isSurrogateAt(s, i):
			i += 3
		default:
			_, size := utf8.DecodeRuneInString(s[i:])
			i += size
		}
	}
	return append(offsets, len(s))
}

// codePointCount is the number of code points codePoints finds in s,
// counted without building the offsets.
func codePointCount(s string) int {
	n := 0
	for i := 0; i < len(s); n++ {
		switch {
		case s[i] < utf8.RuneSelf:
			i++
		case isSurrogateAt(s, i):
			i += 3
		default:
			_, size := utf8.DecodeRuneInString(s[i:])
			i += size
		}
	}
	return n
}

// substringRunes is $substring on code points. An ASCII string is sliced
// directly; any other needs the offset of each code point. The scan ticks
// st.
func substringRunes(st *evalState, str string, start float64, length any) (string, error) {
	err := st.work(len(str) >> 12)
	if err != nil {
		return "", err
	}
	var offsets []int
	n := len(str)
	if !isASCII(str) {
		offsets = codePoints(str)
		n = len(offsets) - 1
	}
	at := func(i int) int {
		if offsets == nil {
			return i
		}
		return offsets[i]
	}
	if float64(n)+start < 0 {
		start = 0
	}
	if l, ok := length.(float64); ok {
		if l <= 0 {
			return "", nil
		}
		end := start + l
		if start < 0 {
			end = float64(n) + start + l
		}
		from, to := jsSliceIndex(start, n), jsSliceIndex(end, n)
		if from >= to {
			return "", nil
		}
		return str[at(from):at(to)], nil
	}
	return str[at(jsSliceIndex(start, n)):], nil
}

func fnSubstring(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	start, _ := numArg(args, 1)
	return substringRunes(c.env.state, s, start, arg(args, 2))
}

func fnSubstringBefore(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	err := c.env.state.work(len(s) >> 12)
	if err != nil {
		return nil, err
	}
	chars := rawString(arg(args, 1))
	if before, _, ok := strings.Cut(s, chars); ok {
		return before, nil
	}
	return s, nil
}

func fnSubstringAfter(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	err := c.env.state.work(len(s) >> 12)
	if err != nil {
		return nil, err
	}
	chars := rawString(arg(args, 1))
	if _, after, ok := strings.Cut(s, chars); ok {
		return after, nil
	}
	return s, nil
}

func fnLowercase(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	err := c.env.state.work(len(s) >> 12)
	if err != nil {
		return nil, err
	}
	return strings.ToLower(s), nil
}

func fnUppercase(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	err := c.env.state.work(len(s) >> 12)
	if err != nil {
		return nil, err
	}
	return strings.ToUpper(s), nil
}

func fnLength(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	err := c.env.state.work(len(s) >> 12)
	if err != nil {
		return nil, err
	}
	return float64(codePointCount(s)), nil
}

func fnTrim(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	st := c.env.state
	// Each run of space, tab, newline or carriage return becomes one space,
	// then a space at either end goes: the bytes are ASCII, so a byte loop
	// leaves the rest of the UTF-8 as it is.
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for i := range len(s) {
		if i&4095 == 4095 {
			err := st.tick()
			if err != nil {
				return nil, err
			}
		}
		if ch := s[i]; ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteByte(s[i])
	}
	return b.String(), nil
}

func fnPad(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	st := c.env.state
	err := st.work(len(s) >> 12)
	if err != nil {
		return nil, err
	}
	width, _ := numArg(args, 1)
	char, _ := strArg(args, 2)
	if char == "" {
		char = " "
	}
	width = math.Trunc(width)
	padLength := math.Abs(width) - float64(codePointCount(s))
	// A NaN width pads nothing, as padLength > 0 is false for it in
	// functions.js.
	if !(padLength > 0) {
		return s, nil
	}
	if padLength > 1e7 {
		return nil, &Error{Code: "D2016", Value: padLength}
	}
	n := int(padLength)
	// Repeat the pad characters only until they cover n code points; a
	// long pad string repeated n times would be n times its length.
	charLen := codePointCount(char)
	count := (n + charLen - 1) / charLen
	err = st.checkString(len(char)*count + len(s))
	if err == nil {
		err = st.work((len(char)*count + len(s)) >> 12)
	}
	if err != nil {
		return nil, err
	}
	padding := strings.Repeat(char, count)
	if charLen > 1 {
		padding, err = substringRunes(st, padding, 0, padLength)
		if err != nil {
			return nil, err
		}
	}
	if width > 0 {
		return s + padding, nil
	}
	return padding + s, nil
}

// evaluateMatcher calls a matcher and checks the shape of what it returns.
func evaluateMatcher(c *callCtx, matcher any, str any) (any, error) {
	result, err := c.call(matcher, str)
	if err != nil {
		return nil, err
	}
	if jsTruthy(result) {
		_, startNum := propertyOf(result, "start").(float64)
		_, groupsArr := propertyOf(result, "groups").(*Array)
		nextFn := isFunction(propertyOf(result, "next"))
		if !startNum && !groupsArr && !nextFn {
			return nil, &Error{Code: "T1010"}
		}
	}
	return result, nil
}

func fnContains(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	token := arg(args, 1)
	if !ok || token == nil {
		return nil, nil
	}
	if t, ok := token.(string); ok {
		err := c.env.state.work(len(s) >> 12)
		if err != nil {
			return nil, err
		}
		return strings.Contains(s, t), nil
	}
	m, err := evaluateMatcher(c, token, s)
	if err != nil {
		return nil, err
	}
	return m != nil, nil
}

func fnMatch(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	limit, hasLimit := numArg(args, 2)
	if hasLimit && limit < 0 {
		return nil, &Error{Code: "D3040", Value: limit, Index: 3.0}
	}
	result := newSequence()
	if hasLimit && limit <= 0 {
		return result, nil
	}
	matches, err := evaluateMatcher(c, arg(args, 1), s)
	if err != nil {
		return nil, err
	}
	for count := 0.0; matches != nil && (!hasLimit || count < limit); count++ {
		item := newObjectCap(3)
		item.Set("match", propertyOf(matches, "match"))
		item.Set("index", propertyOf(matches, "start"))
		item.Set("groups", propertyOf(matches, "groups"))
		err = c.env.state.push(result, item)
		if err != nil {
			return nil, err
		}
		matches, err = evaluateMatcher(c, propertyOf(matches, "next"), nil)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

// parseIntPrefix is parseInt(s, 10): the leading integer, or false.
func parseIntPrefix(s string) (int, bool) {
	s = strings.TrimLeft(s, " \t\n\r\v\f")
	sign := 1
	if s != "" && (s[0] == '+' || s[0] == '-') {
		if s[0] == '-' {
			sign = -1
		}
		s = s[1:]
	}
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	v, err := strconv.Atoi(s[:end])
	if err != nil {
		return 0, false
	}
	return sign * v, true
}

// substituteGroups writes the replacement for one match, its $0 and $n
// replaced by the match and its groups. done is the length of what the
// replacement is appended to: the result is held to MaxLength with it.
func substituteGroups(st *evalState, replacement string, m any, done int) (string, error) {
	groups := items(propertyOf(m, "groups"))
	match, err := textOf(st, propertyOf(m, "match"))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	write := func(s string) error {
		werr := st.checkString(done + b.Len() + len(s))
		if werr == nil {
			werr = st.work(len(s) >> 12)
		}
		if werr != nil {
			return werr
		}
		b.WriteString(s)
		return nil
	}
	position := 0
	index := strings.Index(replacement, "$")
	for index != -1 && position < len(replacement) {
		err = st.tick()
		if err != nil {
			return "", err
		}
		b.WriteString(replacement[position:index])
		position = index + 1
		var dollar byte
		if position < len(replacement) {
			dollar = replacement[position]
		}
		switch dollar {
		case '$':
			b.WriteByte('$')
			position++
		case '0':
			err = write(match)
			if err != nil {
				return "", err
			}
			position++
		default:
			maxDigits := 1
			if len(groups) > 0 {
				maxDigits = int(math.Floor(math.Log(float64(len(groups)))*math.Log10E)) + 1
			}
			idx, ok := parseIntPrefix(replacement[position:min(position+maxDigits, len(replacement))])
			if maxDigits > 1 && idx > len(groups) {
				idx, ok = parseIntPrefix(replacement[position:min(position+maxDigits-1, len(replacement))])
			}
			if ok {
				if len(groups) > 0 && idx >= 1 && idx <= len(groups) {
					if g := groups[idx-1]; g != nil {
						text, err := textOf(st, g)
						if err == nil {
							err = write(text)
						}
						if err != nil {
							return "", err
						}
					}
				}
				position += len(strconv.Itoa(idx))
			} else {
				b.WriteByte('$')
			}
		}
		next := strings.Index(replacement[min(position, len(replacement)):], "$")
		if next >= 0 {
			index = position + next
		} else {
			index = -1
		}
	}
	if position < len(replacement) {
		b.WriteString(replacement[position:])
	}
	return b.String(), nil
}

// textOf is rawString for a value an expression can make as large as it
// likes, such as what a matcher written in JSONata returns: a structured
// value is written out as $string writes it, held to MaxLength.
func textOf(st *evalState, v any) (string, error) {
	switch v.(type) {
	case *Array, *Object:
		return stringValue(st, v, false)
	}
	return rawString(v), nil
}

func fnReplace(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	pattern := arg(args, 1)
	if !ok || pattern == nil {
		return nil, nil
	}
	if pattern == "" {
		return nil, &Error{Code: "D3010", Value: "", Index: 2.0}
	}
	limit, hasLimit := numArg(args, 3)
	if hasLimit && limit < 0 {
		return nil, &Error{Code: "D3011", Value: limit, Index: 4.0}
	}
	replacement := arg(args, 2)
	if hasLimit && limit <= 0 {
		return s, nil
	}
	if p, ok := pattern.(string); ok {
		var b strings.Builder
		position := 0
		count := 0.0
		repl := rawString(replacement)
		if isFunction(replacement) {
			repl = ""
		}
		for index := strings.Index(s, p); index != -1 && (!hasLimit || count < limit); {
			err := c.env.state.checkString(b.Len() + index - position + len(repl))
			if err == nil {
				err = c.env.state.work(1 + (index-position+len(repl))>>12)
			}
			if err != nil {
				return nil, err
			}
			b.WriteString(s[position:index])
			b.WriteString(repl)
			position = index + len(p)
			count++
			next := strings.Index(s[position:], p)
			if next < 0 {
				index = -1
			} else {
				index = position + next
			}
		}
		err := c.env.state.work((len(s) - position) >> 12)
		if err != nil {
			return nil, err
		}
		b.WriteString(s[position:])
		return b.String(), nil
	}

	matches, err := evaluateMatcher(c, pattern, s)
	if err != nil {
		return nil, err
	}
	if matches == nil {
		return s, nil
	}
	st := c.env.state
	u, err := newU16(st, s)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	position := 0
	for count := 0.0; matches != nil && (!hasLimit || count < limit); count++ {
		err = st.tick()
		if err != nil {
			return nil, err
		}
		start := unitIndex(propertyOf(matches, "start"))
		before := u.substring(position, start)
		err = st.checkString(b.Len() + len(before))
		if err == nil {
			err = st.work(len(before) >> 12)
		}
		if err != nil {
			return nil, err
		}
		b.WriteString(before)
		var replaced any
		if r, ok := replacement.(string); ok {
			replaced, err = substituteGroups(st, r, matches, b.Len())
			if err != nil {
				return nil, err
			}
		} else {
			replaced, err = c.call(replacement, matches)
			if err != nil {
				return nil, err
			}
		}
		rs, ok := replaced.(string)
		if !ok {
			return nil, &Error{Code: "D3012", Value: replaced}
		}
		err = st.checkString(b.Len() + len(rs))
		if err == nil {
			err = st.work(len(rs) >> 12)
		}
		if err != nil {
			return nil, err
		}
		b.WriteString(rs)
		var matched string
		matched, err = textOf(st, propertyOf(matches, "match"))
		if err == nil {
			err = st.work(len(matched) >> 12)
		}
		if err != nil {
			return nil, err
		}
		position = start + utf16Len(matched)
		matches, err = evaluateMatcher(c, propertyOf(matches, "next"), nil)
		if err != nil {
			return nil, err
		}
	}
	rest := u.substring(position, u.length())
	err = st.work(len(rest) >> 12)
	if err != nil {
		return nil, err
	}
	b.WriteString(rest)
	return b.String(), nil
}

func numberOr(v any, def float64) float64 {
	if f, ok := v.(float64); ok {
		return f
	}
	return def
}

// toUint32 is JavaScript's ToUint32 for a non-negative number: NaN and
// Infinity are 0, and the rest is truncated modulo 2^32.
func toUint32(f float64) int {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0
	}
	return int(math.Mod(math.Trunc(f), 1<<32))
}

// unitIndex is a match's start or end as a UTF-16 index. A matcher written
// in JSONata can return any number there; one that is not a finite index
// becomes 0, which u16.substring then clamps like any other.
func unitIndex(v any) int {
	f := numberOr(v, 0)
	if !(f >= 0 && f <= math.MaxInt32) {
		return 0
	}
	return int(f)
}

func fnSplit(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	sep := arg(args, 1)
	if !ok || sep == nil {
		return nil, nil
	}
	limit, hasLimit := numArg(args, 2)
	if hasLimit && limit < 0 {
		return nil, &Error{Code: "D3020", Value: limit, Index: 3.0}
	}
	result := &Array{Items: []any{}}
	if hasLimit && limit <= 0 {
		return result, nil
	}
	if sp, ok := sep.(string); ok {
		lim := math.MaxInt
		if hasLimit {
			lim = toUint32(limit) // as String.prototype.split takes it
		}
		// The count is checked before anything is built: splitting into
		// characters makes one string per character.
		st := c.env.state
		err := st.work(len(s) >> 12)
		if err != nil {
			return nil, err
		}
		var n int
		if sp == "" {
			n = utf8.RuneCountInString(s)
		} else {
			n = strings.Count(s, sp) + 1
		}
		err = st.checkArray(min(n, lim))
		if err == nil {
			err = st.work(min(n, lim))
		}
		if err != nil {
			return nil, err
		}
		switch {
		case lim == 0:
		case sp == "":
			for _, r := range s {
				if len(result.Items) >= lim {
					break
				}
				result.push(string(r))
			}
		default:
			for len(result.Items) < lim {
				before, after, found := strings.Cut(s, sp)
				result.push(before)
				if !found {
					break
				}
				s = after
			}
		}
		return result, nil
	}
	matches, err := evaluateMatcher(c, sep, s)
	if err != nil {
		return nil, err
	}
	if matches == nil {
		result.push(s)
		return result, nil
	}
	u, err := newU16(c.env.state, s)
	if err != nil {
		return nil, err
	}
	start := 0
	count := 0.0
	for matches != nil && (!hasLimit || count < limit) {
		err = c.env.state.tick()
		if err != nil {
			return nil, err
		}
		mstart := unitIndex(propertyOf(matches, "start"))
		err = c.env.state.push(result, u.substring(start, mstart))
		if err != nil {
			return nil, err
		}
		start = unitIndex(propertyOf(matches, "end"))
		matches, err = evaluateMatcher(c, propertyOf(matches, "next"), nil)
		if err != nil {
			return nil, err
		}
		count++
	}
	if !hasLimit || count < limit {
		result.push(u.substring(start, u.length()))
	}
	return result, nil
}

func fnJoin(c *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil {
		return nil, nil
	}
	sep, _ := strArg(args, 1)
	st := c.env.state
	err := st.work(len(a.Items))
	if err != nil {
		return nil, err
	}
	parts := make([]string, len(a.Items))
	total := 0
	for i, v := range a.Items {
		parts[i] = rawString(v)
		total += len(parts[i]) + len(sep)
		// Checked before joining: the members can share one long string.
		err = st.checkString(total - len(sep))
		if err != nil {
			return nil, err
		}
	}
	err = st.work(total >> 12)
	if err != nil {
		return nil, err
	}
	return strings.Join(parts, sep), nil
}

func fnFormatBase(_ *callCtx, args []any) (any, error) {
	v, ok := numArg(args, 0)
	if !ok {
		return nil, nil
	}
	v = roundHalfEven(v, 0)
	radix := 10.0
	if r, ok := numArg(args, 1); ok {
		radix = roundHalfEven(r, 0)
	}
	// !(in range) rather than out of range, so that a NaN radix fails too.
	if !(radix >= 2 && radix <= 36) {
		return nil, &Error{Code: "D3100", Value: radix}
	}
	return formatRadix(v, int(radix)), nil
}

// isDecimalNumber matches ^-?[0-9]+(\.[0-9]+)?([Ee][-+]?[0-9]+)?$, the
// strings $number reads as decimal, ticking st for each 4 KiB it reads.
func isDecimalNumber(st *evalState, s string) (bool, error) {
	i := 0
	digits := func() (int, error) {
		from := i
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
			if (i-from)&4095 == 0 {
				err := st.tick()
				if err != nil {
					return 0, err
				}
			}
		}
		return i - from, nil
	}
	if i < len(s) && s[i] == '-' {
		i++
	}
	n, err := digits()
	if err != nil || n == 0 {
		return false, err
	}
	if i < len(s) && s[i] == '.' {
		i++
		n, err = digits()
		if err != nil || n == 0 {
			return false, err
		}
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		n, err = digits()
		if err != nil || n == 0 {
			return false, err
		}
	}
	return i == len(s), nil
}

// isPrefixedNumber is jsonata-js's ^(0[xX][0-9A-Fa-f]+)|(0[oO][0-7]+)|(0[bB][0-1]+)$,
// whose anchors bind only to the first and last alternatives: a 0x number
// at the start, a 0o number anywhere, or a 0b number at the end.
// jsNumberPrefixed then reads the whole string or makes it NaN.
func isPrefixedNumber(s string) bool {
	if len(s) >= 3 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') && isHexDigit(s[2]) {
		return true
	}
	end := len(s)
	for end > 0 && (s[end-1] == '0' || s[end-1] == '1') {
		end--
	}
	if end < len(s) && end >= 2 && s[end-2] == '0' && (s[end-1] == 'b' || s[end-1] == 'B') {
		return true
	}
	for i := 0; i+2 < len(s); i++ {
		if s[i] == '0' && (s[i+1] == 'o' || s[i+1] == 'O') && s[i+2] >= '0' && s[i+2] <= '7' {
			return true
		}
	}
	return false
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func fnNumber(c *callCtx, args []any) (any, error) {
	switch v := arg(args, 0).(type) {
	case nil:
		return nil, nil
	case float64:
		return v, nil
	case bool:
		if v {
			return 1.0, nil
		}
		return 0.0, nil
	case string:
		// isDecimalNumber ticks as it reads; ParseFloat and isPrefixedNumber
		// are each a pass over v, charged here before them.
		st := c.env.state
		err := st.work(1 + len(v)>>11)
		if err != nil {
			return nil, err
		}
		decimal, err := isDecimalNumber(st, v)
		if err != nil {
			return nil, err
		}
		if decimal {
			f, err := strconv.ParseFloat(v, 64)
			if err == nil && !math.IsInf(f, 0) {
				return f, nil
			}
		}
		if isPrefixedNumber(v) {
			return jsNumberPrefixed(v), nil
		}
	default:
	}
	return nil, &Error{Code: "D3030", Value: arg(args, 0), Index: 1.0}
}

// jsNumberPrefixed is Number(s) for a 0x, 0o or 0b literal; anything else
// in the string makes it NaN.
func jsNumberPrefixed(s string) float64 {
	if len(s) < 3 {
		return math.NaN()
	}
	base := 0
	switch s[1] {
	case 'x', 'X':
		base = 16
	case 'o', 'O':
		base = 8
	case 'b', 'B':
		base = 2
	default:
	}
	v, err := strconv.ParseUint(s[2:], base, 64)
	if err != nil {
		return math.NaN()
	}
	return float64(v)
}

func mathFn(f func(float64) float64) func(*callCtx, []any) (any, error) {
	return func(_ *callCtx, args []any) (any, error) {
		v, ok := numArg(args, 0)
		if !ok {
			return nil, nil
		}
		return f(v), nil
	}
}

// roundHalfEven is $round: half to even at the given decimal precision,
// shifting by rewriting the exponent as functions.js does.
func roundHalfEven(arg float64, precision float64) float64 {
	if precision != 0 {
		arg = shiftExponent(arg, precision)
	}
	result := jsRound(arg)
	diff := result - arg
	if math.Abs(diff) == 0.5 && math.Abs(math.Mod(result, 2)) == 1 {
		result--
	}
	if precision != 0 {
		result = shiftExponent(result, -precision)
	}
	if result == 0 {
		result = 0
	}
	return result
}

func shiftExponent(v, by float64) float64 {
	s := formatJSNumber(v)
	mant, exp, hasExp := strings.Cut(s, "e")
	e := by
	if hasExp {
		x, _ := strconv.ParseFloat(exp, 64)
		e = x + by
	}
	f, err := strconv.ParseFloat(mant+"e"+formatJSNumber(e), 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return math.NaN()
	}
	return f
}

func fnRound(_ *callCtx, args []any) (any, error) {
	v, ok := numArg(args, 0)
	if !ok {
		return nil, nil
	}
	precision, _ := numArg(args, 1)
	return roundHalfEven(v, precision), nil
}

func fnSqrt(_ *callCtx, args []any) (any, error) {
	v, ok := numArg(args, 0)
	if !ok {
		return nil, nil
	}
	if v < 0 {
		return nil, &Error{Code: "D3060", Value: v, Index: 1.0}
	}
	return math.Sqrt(v), nil
}

func fnPower(_ *callCtx, args []any) (any, error) {
	v, ok := numArg(args, 0)
	if !ok {
		return nil, nil
	}
	exp, _ := numArg(args, 1)
	r := jsPow(v, exp)
	if math.IsInf(r, 0) || math.IsNaN(r) {
		return nil, &Error{Code: "D3061", Value: v, Exp: exp, Index: 1.0}
	}
	return r, nil
}

// jsPow is Math.pow, which differs from math.Pow for a base of ±1 and an
// infinite exponent.
func jsPow(x, y float64) float64 {
	if math.IsInf(y, 0) && math.Abs(x) == 1 {
		return math.NaN()
	}
	return math.Pow(x, y)
}

func fnRandom(_ *callCtx, _ []any) (any, error) {
	return rand.Float64(), nil //nolint:gosec // $random is not for secrets
}

// boolean is $boolean: undefined for undefined, otherwise a bool.
func boolean(st *evalState, v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	return truthy(st, v, 0, nil)
}

// truthy is $boolean of v nested depth arrays down. An array is true when
// any item is. seen holds the nested arrays already found false: a true
// item ends the whole walk, so an array met again through a shared part is
// false and is not walked twice, and a value whose parts repeat takes one
// step per distinct array. Past maxValueDepth it fails D1011, which keeps
// the recursion off the end of the goroutine stack.
func truthy(st *evalState, v any, depth int, seen map[*Array]struct{}) (bool, error) {
	switch t := v.(type) {
	case *Array:
		if depth > maxValueDepth {
			return false, depthError()
		}
		if _, ok := seen[t]; ok {
			return false, nil
		}
		err := st.work(len(t.Items))
		if err != nil {
			return false, err
		}
		for _, it := range t.Items {
			if inner, ok := it.(*Array); ok && seen == nil && len(inner.Items) > 0 {
				seen = map[*Array]struct{}{}
			}
			b, err := truthy(st, it, depth+1, seen)
			if err != nil || b {
				return b, err
			}
		}
		if seen != nil {
			seen[t] = struct{}{}
		}
		return false, nil
	case string:
		return t != "", nil
	case float64:
		n, err := isNumeric(t)
		if err != nil {
			return false, err
		}
		return n && t != 0, nil
	case *Object:
		return t.Len() > 0, nil
	case bool:
		return t, nil
	}
	return false, nil
}

func fnBoolean(c *callCtx, args []any) (any, error) { return boolean(c.env.state, arg(args, 0)) }

func fnNot(c *callCtx, args []any) (any, error) {
	v := arg(args, 0)
	if v == nil {
		return nil, nil
	}
	b, err := boolize(c.env.state, v)
	if err != nil {
		return nil, err
	}
	return !b, nil
}

// hofArgs is hofFuncArgs: the value, then the index and the whole input if
// the function takes them.
func hofArgs(fn any, a1, a2, a3 any) []any {
	args := []any{a1}
	n := functionArity(fn)
	if n >= 2 {
		args = append(args, a2)
	}
	if n >= 3 {
		args = append(args, a3)
	}
	return args
}

func fnMap(c *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil {
		return nil, nil
	}
	fn := arg(args, 1)
	st := c.env.state
	result := newSequence()
	for i, v := range a.Items {
		err := st.tick()
		if err != nil {
			return nil, err
		}
		res, err := c.call(fn, hofArgs(fn, v, float64(i), a)...)
		if err != nil {
			return nil, err
		}
		if res != nil {
			err = st.push(result, res)
			if err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

func fnFilter(c *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil {
		return nil, nil
	}
	fn := arg(args, 1)
	st := c.env.state
	result := newSequence()
	for i, v := range a.Items {
		err := st.tick()
		if err != nil {
			return nil, err
		}
		res, err := c.call(fn, hofArgs(fn, v, float64(i), a)...)
		if err != nil {
			return nil, err
		}
		b, err := boolize(st, res)
		if err != nil {
			return nil, err
		}
		if b {
			err = st.push(result, v)
			if err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

func fnSingle(c *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil {
		return nil, nil
	}
	fn := arg(args, 1)
	found := false
	var result any
	for i, v := range a.Items {
		err := c.env.state.tick()
		if err != nil {
			return nil, err
		}
		positive := true
		if fn != nil {
			res, err := c.call(fn, hofArgs(fn, v, float64(i), a)...)
			if err != nil {
				return nil, err
			}
			b, err := boolize(c.env.state, res)
			if err != nil {
				return nil, err
			}
			positive = b
		}
		if positive {
			if found {
				return nil, &Error{Code: "D3138", Index: float64(i)}
			}
			result = v
			found = true
		}
	}
	if !found {
		return nil, &Error{Code: "D3139"}
	}
	return result, nil
}

func fnZip(c *callCtx, args []any) (any, error) {
	length := math.MaxInt
	for _, a := range args {
		if arr, ok := a.(*Array); ok {
			length = min(length, len(arr.Items))
		} else {
			length = 0
		}
	}
	if len(args) == 0 {
		length = 0
	}
	result := &Array{Items: make([]any, 0, length)}
	for i := range length {
		err := c.env.state.work(1 + len(args))
		if err != nil {
			return nil, err
		}
		t := &Array{Items: make([]any, len(args))}
		for j, a := range args {
			if arr, ok := a.(*Array); ok {
				t.Items[j] = arr.Items[i]
			}
		}
		result.push(t)
	}
	return result, nil
}

func fnFoldLeft(c *callCtx, args []any) (any, error) {
	seq := arrayArg(args)
	if seq == nil {
		return nil, nil
	}
	fn := arg(args, 1)
	arity := functionArity(fn)
	if arity < 2 {
		return nil, &Error{Code: "D3050", Index: 1.0}
	}
	var result any
	index := 0
	if init := arg(args, 2); init == nil && len(seq.Items) > 0 {
		result = seq.Items[0]
		index = 1
	} else {
		result = init
	}
	for ; index < len(seq.Items); index++ {
		err := c.env.state.tick()
		if err != nil {
			return nil, err
		}
		cargs := []any{result, seq.Items[index]}
		if arity >= 3 {
			cargs = append(cargs, float64(index))
		}
		if arity >= 4 {
			cargs = append(cargs, seq)
		}
		result, err = c.call(fn, cargs...)
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}

func fnSift(c *callCtx, args []any) (any, error) {
	obj, _ := arg(args, 0).(*Object)
	fn := arg(args, 1)
	st := c.env.state
	result := NewObject()
	if obj != nil {
		for _, k := range append([]string(nil), obj.keys...) {
			err := st.tick()
			if err != nil {
				return nil, err
			}
			v := obj.vals[k]
			res, err := c.call(fn, hofArgs(fn, v, k, obj)...)
			if err != nil {
				return nil, err
			}
			b, err := boolize(st, res)
			if err != nil {
				return nil, err
			}
			if b {
				result.Set(k, v)
			}
		}
	}
	if result.Len() == 0 {
		return nil, nil
	}
	return result, nil
}

// keysOf is $keys: an object's keys, or the keys of every object in an
// array and the arrays nested in it, each once, in the order first met.
// Every key it looks at ticks st.
func keysOf(st *evalState, v any) (*Array, error) {
	result := newSequence()
	var keys []string
	switch t := v.(type) {
	case *Array:
		merged := NewObject()
		err := collectKeys(st, t, merged, 0, map[*Array]struct{}{})
		if err != nil {
			return nil, err
		}
		keys = merged.keys
	case *Object:
		keys = t.keys
	default:
	}
	err := st.work(len(keys))
	if err != nil {
		return nil, err
	}
	result.Items = make([]any, len(keys))
	for i, k := range keys {
		result.Items[i] = k
	}
	return result, nil
}

// collectKeys adds the keys of the objects in a, and in the arrays nested in
// it, to into. An array met again through a shared part has nothing new to
// add and is skipped; past maxValueDepth it fails D1011.
func collectKeys(st *evalState, a *Array, into *Object, depth int, seen map[*Array]struct{}) error {
	if depth > maxValueDepth {
		return depthError()
	}
	seen[a] = struct{}{}
	for _, it := range a.Items {
		err := st.tick()
		if err != nil {
			return err
		}
		switch t := it.(type) {
		case *Object:
			for _, k := range t.keys {
				err = st.tick()
				if err != nil {
					return err
				}
				into.Set(k, true)
			}
		case *Array:
			if _, ok := seen[t]; ok {
				continue
			}
			err := collectKeys(st, t, into, depth+1, seen)
			if err != nil {
				return err
			}
		default:
		}
	}
	return nil
}

func fnKeys(c *callCtx, args []any) (any, error) { return keysOf(c.env.state, arg(args, 0)) }

// lookup is $lookup, which the evaluator also uses for every name step.
func lookup(st *evalState, input any, key string) any {
	return lookupAt(st, input, key, 0)
}

func lookupAt(st *evalState, input any, key string, depth int) any {
	switch t := input.(type) {
	case *Array:
		enterValue(st, depth)
		result := newSequence()
		for _, it := range t.Items {
			st.mustTick()
			res := lookupAt(st, it, key, depth+1)
			if res == nil {
				continue
			}
			// Each value found is copied into the result, an array's
			// items one by one, so the result is checked against
			// MaxLength first, and the copy ticks.
			n := valueCount(res)
			must(st.checkArray(len(result.Items) + n))
			must(st.work(n))
			if a, ok := res.(*Array); ok {
				result.Items = append(result.Items, a.Items...)
			} else {
				result.push(res)
			}
		}
		return result
	case *Object:
		return t.vals[key]
	}
	return nil
}

func fnLookup(c *callCtx, args []any) (any, error) {
	return lookup(c.env.state, arg(args, 0), rawString(arg(args, 1))), nil
}

// appendInto is appendValues onto an array the caller built and owns: it
// adds v, or v's items when v is an array, in place, instead of copying a
// for every value appended. a must not be shared with anything else.
func appendInto(a *Array, v any) {
	if v == nil {
		return
	}
	if va, ok := v.(*Array); ok {
		a.Items = append(a.Items, va.Items...)
		return
	}
	a.Items = append(a.Items, v)
}

// appendValues is $append: undefined gives the other value, and the result
// is a new plain array.
func appendValues(a1, a2 any) any {
	if a1 == nil {
		return a2
	}
	if a2 == nil {
		return a1
	}
	var left, right []any
	if a, ok := a1.(*Array); ok {
		left = a.Items
	} else {
		left = []any{a1}
	}
	if a, ok := a2.(*Array); ok {
		right = a.Items
	} else {
		right = []any{a2}
	}
	out := make([]any, 0, len(left)+len(right))
	out = append(out, left...)
	out = append(out, right...)
	return &Array{Items: out}
}

func fnAppend(c *callCtx, args []any) (any, error) {
	// Checked before appending, so a $append that doubles its input stops
	// before it allocates the array that would pass MaxLength.
	n := valueCount(arg(args, 0)) + valueCount(arg(args, 1))
	err := c.env.state.checkArray(n)
	if err == nil {
		err = c.env.state.work(n)
	}
	if err != nil {
		return nil, err
	}
	return appendValues(arg(args, 0), arg(args, 1)), nil
}

// valueCount is how many items appending v adds: an array's length, or one.
func valueCount(v any) int {
	if a, ok := v.(*Array); ok {
		return len(a.Items)
	}
	return 1
}

func fnExists(_ *callCtx, args []any) (any, error) { return arg(args, 0) != nil, nil }

// spread is $spread. For an array it appends each member's spread in turn;
// as in functions.js, the first defined one makes the result a plain array,
// and an array with none stays an empty sequence.
func spread(st *evalState, v any, depth int) any {
	switch t := v.(type) {
	case *Array:
		enterValue(st, depth)
		var result *Array
		for _, it := range t.Items {
			st.mustTick()
			s := spread(st, it, depth+1)
			if s == nil {
				continue
			}
			if result == nil {
				result = &Array{}
			}
			n := valueCount(s)
			must(st.checkArray(len(result.Items) + n))
			must(st.work(n))
			appendInto(result, s)
		}
		if result == nil {
			return newSequence()
		}
		return result
	case *Object:
		result := newSequence()
		must(st.work(t.Len()))
		for _, k := range t.keys {
			o := newObjectCap(1)
			o.Set(k, t.vals[k])
			result.push(o)
		}
		return result
	}
	return v
}

func fnSpread(c *callCtx, args []any) (any, error) { return spread(c.env.state, arg(args, 0), 0), nil }

func fnMerge(c *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil {
		return nil, nil
	}
	st := c.env.state
	var keys []string
	vals := map[string]any{}
	for _, it := range a.Items {
		err := st.tick()
		if err != nil {
			return nil, err
		}
		if o, ok := it.(*Object); ok {
			for _, k := range o.keys {
				err = st.tick()
				if err != nil {
					return nil, err
				}
				if _, seen := vals[k]; !seen {
					keys = append(keys, k)
				}
				vals[k] = o.vals[k]
			}
		}
	}
	return orderedObject(st, keys, vals), nil
}

func fnReverse(c *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil {
		return nil, nil
	}
	if len(a.Items) <= 1 {
		return a, nil
	}
	err := c.env.state.work(len(a.Items))
	if err != nil {
		return nil, err
	}
	out := make([]any, len(a.Items))
	for i, v := range a.Items {
		out[len(out)-1-i] = v
	}
	return &Array{Items: out}, nil
}

func fnEach(c *callCtx, args []any) (any, error) {
	obj, _ := arg(args, 0).(*Object)
	fn := arg(args, 1)
	result := newSequence()
	if obj == nil {
		return result, nil
	}
	st := c.env.state
	for _, k := range append([]string(nil), obj.keys...) {
		err := st.tick()
		if err != nil {
			return nil, err
		}
		v, ok := obj.vals[k]
		if !ok {
			continue
		}
		res, err := c.call(fn, hofArgs(fn, v, k, obj)...)
		if err != nil {
			return nil, err
		}
		if res != nil {
			err = st.push(result, res)
			if err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

func fnError(_ *callCtx, args []any) (any, error) {
	msg, _ := strArg(args, 0)
	if msg == "" {
		msg = "$error() function evaluated"
	}
	return nil, &Error{Code: "D3137", text: msg}
}

func fnAssert(_ *callCtx, args []any) (any, error) {
	if !jsTruthy(arg(args, 0)) {
		msg, _ := strArg(args, 1)
		if msg == "" {
			msg = "$assert() statement failed"
		}
		return nil, &Error{Code: "D3141", text: msg}
	}
	return nil, nil
}

func typeName(v any) (any, error) {
	switch v.(type) {
	case nil:
		return nil, nil
	case Null:
		return "null", nil
	case float64:
		n, err := isNumeric(v)
		if err != nil {
			return nil, err
		}
		if n {
			return "number", nil
		}
		return "object", nil
	case string:
		return "string", nil
	case bool:
		return "boolean", nil
	case *Array:
		return "array", nil
	case *lambda, *native, *goFunc:
		return "function", nil
	}
	return "object", nil
}

func fnType(_ *callCtx, args []any) (any, error) { return typeName(arg(args, 0)) }

func fnSort(c *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if arg(args, 0) == nil {
		return nil, nil
	}
	if a == nil || len(a.Items) <= 1 {
		return arg(args, 0), nil
	}
	comparator := arg(args, 1)
	var swap func(x, y any) (bool, error)
	st := c.env.state
	if comparator == nil {
		numbers, err := isArrayOfNumbers(st, a)
		if err != nil {
			return nil, err
		}
		strs := false
		if !numbers {
			strs, err = isArrayOfStrings(st, a)
			if err != nil {
				return nil, err
			}
		}
		if !numbers && !strs {
			return nil, &Error{Code: "D3070", Index: 1.0}
		}
		swap = func(x, y any) (bool, error) {
			err := st.work(1 + stringWork(x, y))
			if err != nil {
				return false, err
			}
			if xs, ok := x.(string); ok {
				ys, _ := y.(string)
				return compareUTF16(xs, ys) > 0, nil
			}
			xn, _ := x.(float64)
			yn, _ := y.(float64)
			return xn > yn, nil
		}
	} else {
		swap = func(x, y any) (bool, error) {
			// A comparator that does no work of its own still costs the
			// sort a tick for each comparison.
			err := st.tick()
			if err != nil {
				return false, err
			}
			r, err := c.call(comparator, x, y)
			if err != nil {
				return false, err
			}
			return jsTruthy(r), nil
		}
	}
	sorted, err := mergeSort(st, a.Items, swap)
	if err != nil {
		return nil, err
	}
	return &Array{Items: sorted}, nil
}

func fnShuffle(c *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil {
		return nil, nil
	}
	if len(a.Items) <= 1 {
		return a, nil
	}
	err := c.env.state.work(len(a.Items))
	if err != nil {
		return nil, err
	}
	out := make([]any, len(a.Items))
	for i, v := range a.Items {
		j := rand.IntN(i + 1) //nolint:gosec // $shuffle is not for secrets
		if i != j {
			out[i] = out[j]
		}
		out[j] = v
	}
	return &Array{Items: out}, nil
}

// fnDistinct keeps the first of each run of deep-equal members. Strings,
// numbers, booleans and null are found in a set; only objects, arrays and
// functions are compared with each other one by one, with a tick per
// comparison so that many distinct objects still time out.
func fnDistinct(c *callCtx, args []any) (any, error) {
	v := arg(args, 0)
	a, ok := v.(*Array)
	if !ok || len(a.Items) <= 1 {
		return v, nil
	}
	st := c.env.state
	results := &Array{sequence: a.sequence}
	scalars := map[any]struct{}{}
	var others []any
	for _, it := range a.Items {
		// Finding a string in the set reads all of it.
		err := st.work(1 + stringWork(it, it))
		if err != nil {
			return nil, err
		}
		switch it.(type) {
		case string, float64, bool, Null:
			// NaN is never found again, as NaN === NaN is false.
			if _, dup := scalars[it]; dup {
				continue
			}
			scalars[it] = struct{}{}
		default:
			dup := false
			for _, r := range others {
				err = st.tick()
				if err != nil {
					return nil, err
				}
				if isDeepEqual(st, it, r) {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			others = append(others, it)
		}
		err = st.push(results, it)
		if err != nil {
			return nil, err
		}
	}
	return results, nil
}

func fnBase64Encode(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	err := c.env.state.work(len(s) >> 12)
	if err != nil {
		return nil, err
	}
	units := utf16.Encode([]rune(s))
	b := make([]byte, len(units))
	for i, u := range units {
		b[i] = byte(u & 0xFF) // Buffer.from(str, "binary") keeps the low byte
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

func fnBase64Decode(c *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	err := c.env.state.work(len(s) >> 12)
	if err != nil {
		return nil, err
	}
	var clean strings.Builder
	for i := range len(s) {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '+', c == '/':
			clean.WriteByte(c)
		case c == '-':
			clean.WriteByte('+')
		case c == '_':
			clean.WriteByte('/')
		default:
		}
		if c == '=' {
			break
		}
	}
	enc := clean.String()
	if len(enc)%4 == 1 {
		enc = enc[:len(enc)-1]
	}
	b, err := base64.RawStdEncoding.DecodeString(enc)
	if err != nil {
		return "", nil //nolint:nilerr // Buffer.from never fails; what it cannot decode is empty
	}
	runes := make([]rune, len(b))
	for i, c := range b {
		runes[i] = rune(c)
	}
	return string(runes), nil
}

func urlFn(name string, f func(string) (string, bool)) func(*callCtx, []any) (any, error) {
	return func(c *callCtx, args []any) (any, error) {
		s, ok := strArg(args, 0)
		if !ok {
			return nil, nil
		}
		err := c.env.state.work(len(s) >> 12)
		if err != nil {
			return nil, err
		}
		r, ok := f(s)
		if !ok {
			return nil, &Error{Code: "D3140", Value: s, Function: name}
		}
		return r, nil
	}
}

const (
	uriUnreservedMarks = "-_.!~*'()"
	uriReserved        = ";/?:@&=+$,#"
)

func encodeURIWith(s, keep string) (string, bool) {
	if hasLoneSurrogate(s) || !utf8.ValidString(s) {
		return "", false
	}
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if c < utf8.RuneSelf && (isAlnum(c) && c != '_' || strings.IndexByte(keep, c) >= 0) {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&15])
	}
	return b.String(), true
}

func encodeURIComponentSafe(s string) (string, bool) { return encodeURIWith(s, uriUnreservedMarks) }

func encodeURISafe(s string) (string, bool) {
	return encodeURIWith(s, uriUnreservedMarks+uriReserved)
}

func decodeURIWith(s, reserved string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 >= len(s) || !isHex(s[i+1:i+3]) {
			return "", false
		}
		v, _ := strconv.ParseUint(s[i+1:i+3], 16, 8)
		c := byte(v)
		if c < utf8.RuneSelf {
			if strings.IndexByte(reserved, c) >= 0 {
				b.WriteString(s[i : i+3])
			} else {
				b.WriteByte(c)
			}
			i += 2
			continue
		}
		var n int
		switch {
		case c&0xE0 == 0xC0:
			n = 2
		case c&0xF0 == 0xE0:
			n = 3
		case c&0xF8 == 0xF0:
			n = 4
		default:
			return "", false
		}
		buf := []byte{c}
		j := i + 3
		for k := 1; k < n; k++ {
			if j+2 >= len(s)+0 && j+2 > len(s)-1 || s[j] != '%' || !isHex(s[j+1:j+3]) {
				return "", false
			}
			v, _ := strconv.ParseUint(s[j+1:j+3], 16, 8)
			buf = append(buf, byte(v))
			j += 3
		}
		r, size := utf8.DecodeRune(buf)
		if r == utf8.RuneError || size != n {
			return "", false
		}
		b.Write(buf)
		i = j - 1
	}
	return b.String(), true
}

func decodeURIComponent(s string) (string, bool) { return decodeURIWith(s, "") }

func decodeURI(s string) (string, bool) { return decodeURIWith(s, uriReserved) }

func fnEval(c *callCtx, args []any) (any, error) {
	expr, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	input := c.input
	if len(args) > 1 && args[1] != nil {
		input = args[1]
		if a, ok := input.(*Array); ok && !a.sequence {
			input = &Array{Items: []any{a}, sequence: true, outerWrapper: true}
		}
	}
	err := c.env.state.work(len(expr) >> 12)
	if err != nil {
		return nil, err
	}
	// The up-front charge covers the lexer's scan of each token, a pass over
	// its bytes; the parser ticks for each token and node on top of it.
	ast, err := parseIn(c.env.state, expr)
	if err != nil {
		inner := asError(err)
		return nil, &Error{Code: "D3120", Value: inner.Message, Err: evalCause(inner)}
	}
	result, err := evaluate(ast, input, c.env)
	if err != nil {
		inner := asError(err)
		// A timeout stops the evaluation $eval is part of: it is not an
		// error of the expression evaluated.
		if inner == nil || inner.Code == "D1012" {
			return nil, err
		}
		inner.populate()
		return nil, &Error{Code: "D3121", Value: inner.Message, Err: evalCause(inner)}
	}
	return result, nil
}

// evalCause is the error to keep as Err of a $eval error: for an error that
// is itself from a nested $eval, the one at the bottom, so that recursion
// through $eval keeps two errors alive rather than one per level.
func evalCause(inner *Error) *Error {
	if (inner.Code == "D3120" || inner.Code == "D3121") && inner.Err != nil {
		return inner.Err
	}
	return inner
}

func fnClone(c *callCtx, args []any) (any, error) {
	v := arg(args, 0)
	if v == nil {
		return nil, nil
	}
	st := c.env.state
	s, err := stringValue(st, v, false)
	if err != nil {
		return nil, err
	}
	return decodeTicked([]byte(s), st)
}
