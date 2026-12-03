package jsonata

import (
	"encoding/base64"
	"errors"
	"math"
	"math/rand/v2"
	"regexp"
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

func fnSum(_ *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil {
		return nil, nil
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

func fnMax(_ *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil || len(a.Items) == 0 {
		return nil, nil
	}
	m := math.Inf(-1)
	for _, v := range a.Items {
		f, _ := v.(float64)
		m = math.Max(m, f)
	}
	return m, nil
}

func fnMin(_ *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil || len(a.Items) == 0 {
		return nil, nil
	}
	m := math.Inf(1)
	for _, v := range a.Items {
		f, _ := v.(float64)
		m = math.Min(m, f)
	}
	return m, nil
}

func fnAverage(_ *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil || len(a.Items) == 0 {
		return nil, nil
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
	return stringify(v, pretty, st.stringLimit())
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

func codePointCount(s string) int {
	if isASCII(s) {
		return len(s)
	}
	return len(codePoints(s)) - 1
}

func substringRunes(str string, start float64, length any) string {
	offsets := codePoints(str)
	n := len(offsets) - 1
	if float64(n)+start < 0 {
		start = 0
	}
	if l, ok := length.(float64); ok {
		if l <= 0 {
			return ""
		}
		end := start + l
		if start < 0 {
			end = float64(n) + start + l
		}
		from, to := jsSliceIndex(start, n), jsSliceIndex(end, n)
		if from >= to {
			return ""
		}
		return str[offsets[from]:offsets[to]]
	}
	return str[offsets[jsSliceIndex(start, n)]:]
}

func fnSubstring(_ *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	start, _ := numArg(args, 1)
	return substringRunes(s, start, arg(args, 2)), nil
}

func fnSubstringBefore(_ *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	chars := rawString(arg(args, 1))
	if before, _, ok := strings.Cut(s, chars); ok {
		return before, nil
	}
	return s, nil
}

func fnSubstringAfter(_ *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	chars := rawString(arg(args, 1))
	if _, after, ok := strings.Cut(s, chars); ok {
		return after, nil
	}
	return s, nil
}

func fnLowercase(_ *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	return strings.ToLower(s), nil
}

func fnUppercase(_ *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	return strings.ToUpper(s), nil
}

func fnLength(_ *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	return float64(codePointCount(s)), nil
}

var whitespaceRun = regexp.MustCompile(`[ \t\n\r]+`)

func fnTrim(_ *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	r := whitespaceRun.ReplaceAllString(s, " ")
	r = strings.TrimPrefix(r, " ")
	r = strings.TrimSuffix(r, " ")
	return r, nil
}

func fnPad(_ *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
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
	padding := strings.Repeat(char, (n+charLen-1)/charLen)
	if charLen > 1 {
		padding = substringRunes(padding, 0, padLength)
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
		err = c.env.state.tick()
		if err != nil {
			return nil, err
		}
		item := newObjectCap(3)
		item.Set("match", propertyOf(matches, "match"))
		item.Set("index", propertyOf(matches, "start"))
		item.Set("groups", propertyOf(matches, "groups"))
		result.push(item)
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

func substituteGroups(replacement string, m any) string {
	groups := items(propertyOf(m, "groups"))
	match := rawString(propertyOf(m, "match"))
	var b strings.Builder
	position := 0
	index := strings.Index(replacement, "$")
	for index != -1 && position < len(replacement) {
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
			b.WriteString(match)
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
						b.WriteString(rawString(g))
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
	return b.String()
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
				err = c.env.state.tick()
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
	u := newU16(s)
	var b strings.Builder
	position := 0
	for count := 0.0; matches != nil && (!hasLimit || count < limit); count++ {
		err = c.env.state.tick()
		if err != nil {
			return nil, err
		}
		start := unitIndex(propertyOf(matches, "start"))
		b.WriteString(u.substring(position, start))
		var replaced any
		if r, ok := replacement.(string); ok {
			replaced = substituteGroups(r, matches)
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
		err = c.env.state.checkString(b.Len() + len(rs))
		if err != nil {
			return nil, err
		}
		b.WriteString(rs)
		position = start + utf16Len(rawString(propertyOf(matches, "match")))
		matches, err = evaluateMatcher(c, propertyOf(matches, "next"), nil)
		if err != nil {
			return nil, err
		}
	}
	b.WriteString(u.substring(position, u.length()))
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
		var n int
		if sp == "" {
			n = utf8.RuneCountInString(s)
		} else {
			n = strings.Count(s, sp) + 1
		}
		err := c.env.state.checkArray(min(n, lim))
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
	u := newU16(s)
	start := 0
	count := 0.0
	for matches != nil && (!hasLimit || count < limit) {
		err = c.env.state.tick()
		if err != nil {
			return nil, err
		}
		mstart := unitIndex(propertyOf(matches, "start"))
		result.push(u.substring(start, mstart))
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
	parts := make([]string, len(a.Items))
	total := 0
	for i, v := range a.Items {
		parts[i] = rawString(v)
		total += len(parts[i]) + len(sep)
		// Checked before joining: the members can share one long string.
		err := c.env.state.checkString(total - len(sep))
		if err != nil {
			return nil, err
		}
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

var (
	decimalNumber  = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?([Ee][-+]?[0-9]+)?$`)
	prefixedNumber = regexp.MustCompile(`^(0[xX][0-9A-Fa-f]+)|(0[oO][0-7]+)|(0[bB][0-1]+)$`)
)

func fnNumber(_ *callCtx, args []any) (any, error) {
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
		if decimalNumber.MatchString(v) {
			f, err := strconv.ParseFloat(v, 64)
			if err == nil && !math.IsInf(f, 0) {
				return f, nil
			}
		}
		if prefixedNumber.MatchString(v) {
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
func boolean(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	return truthy(v, 0, nil)
}

// truthy is $boolean of v nested depth arrays down. An array is true when
// any item is. seen holds the nested arrays already found false: a true
// item ends the whole walk, so an array met again through a shared part is
// false and is not walked twice, and a value whose parts repeat takes one
// step per distinct array. Past maxValueDepth it fails D1011, which keeps
// the recursion off the end of the goroutine stack.
func truthy(v any, depth int, seen map[*Array]struct{}) (bool, error) {
	switch t := v.(type) {
	case *Array:
		if depth > maxValueDepth {
			return false, depthError()
		}
		if _, ok := seen[t]; ok {
			return false, nil
		}
		for _, it := range t.Items {
			if inner, ok := it.(*Array); ok && seen == nil && len(inner.Items) > 0 {
				seen = map[*Array]struct{}{}
			}
			b, err := truthy(it, depth+1, seen)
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

func fnBoolean(_ *callCtx, args []any) (any, error) { return boolean(arg(args, 0)) }

func fnNot(_ *callCtx, args []any) (any, error) {
	v := arg(args, 0)
	if v == nil {
		return nil, nil
	}
	b, err := boolize(v)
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
	result := newSequence()
	for i, v := range a.Items {
		res, err := c.call(fn, hofArgs(fn, v, float64(i), a)...)
		if err != nil {
			return nil, err
		}
		if res != nil {
			result.push(res)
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
	result := newSequence()
	for i, v := range a.Items {
		res, err := c.call(fn, hofArgs(fn, v, float64(i), a)...)
		if err != nil {
			return nil, err
		}
		b, err := boolize(res)
		if err != nil {
			return nil, err
		}
		if b {
			result.push(v)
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
		positive := true
		if fn != nil {
			res, err := c.call(fn, hofArgs(fn, v, float64(i), a)...)
			if err != nil {
				return nil, err
			}
			b, err := boolize(res)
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

func fnZip(_ *callCtx, args []any) (any, error) {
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
		cargs := []any{result, seq.Items[index]}
		if arity >= 3 {
			cargs = append(cargs, float64(index))
		}
		if arity >= 4 {
			cargs = append(cargs, seq)
		}
		var err error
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
	result := NewObject()
	if obj != nil {
		for _, k := range append([]string(nil), obj.keys...) {
			v := obj.vals[k]
			res, err := c.call(fn, hofArgs(fn, v, k, obj)...)
			if err != nil {
				return nil, err
			}
			b, err := boolize(res)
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
func keysOf(v any) (*Array, error) {
	result := newSequence()
	switch t := v.(type) {
	case *Array:
		merged := NewObject()
		err := collectKeys(t, merged, 0, map[*Array]struct{}{})
		if err != nil {
			return nil, err
		}
		for _, k := range merged.keys {
			result.push(k)
		}
	case *Object:
		for _, k := range t.keys {
			result.push(k)
		}
	default:
	}
	return result, nil
}

// collectKeys adds the keys of the objects in a, and in the arrays nested in
// it, to into. An array met again through a shared part has nothing new to
// add and is skipped; past maxValueDepth it fails D1011.
func collectKeys(a *Array, into *Object, depth int, seen map[*Array]struct{}) error {
	if depth > maxValueDepth {
		return depthError()
	}
	seen[a] = struct{}{}
	for _, it := range a.Items {
		switch t := it.(type) {
		case *Object:
			for _, k := range t.keys {
				into.Set(k, true)
			}
		case *Array:
			if _, ok := seen[t]; ok {
				continue
			}
			err := collectKeys(t, into, depth+1, seen)
			if err != nil {
				return err
			}
		default:
		}
	}
	return nil
}

func fnKeys(_ *callCtx, args []any) (any, error) { return keysOf(arg(args, 0)) }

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
			res := lookupAt(st, it, key, depth+1)
			if res == nil {
				continue
			}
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
	err := c.env.state.checkArray(valueCount(arg(args, 0)) + valueCount(arg(args, 1)))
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
			s := spread(st, it, depth+1)
			if s == nil {
				continue
			}
			if result == nil {
				result = &Array{}
			}
			appendInto(result, s)
		}
		if result == nil {
			return newSequence()
		}
		return result
	case *Object:
		result := newSequence()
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

func fnMerge(_ *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil {
		return nil, nil
	}
	result := NewObject()
	for _, it := range a.Items {
		if o, ok := it.(*Object); ok {
			for _, k := range o.keys {
				result.Set(k, o.vals[k])
			}
		}
	}
	return result, nil
}

func fnReverse(_ *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil {
		return nil, nil
	}
	if len(a.Items) <= 1 {
		return a, nil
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
	for _, k := range append([]string(nil), obj.keys...) {
		v, ok := obj.vals[k]
		if !ok {
			continue
		}
		res, err := c.call(fn, hofArgs(fn, v, k, obj)...)
		if err != nil {
			return nil, err
		}
		if res != nil {
			result.push(res)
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
	if comparator == nil {
		numbers, err := isArrayOfNumbers(a)
		if err != nil {
			return nil, err
		}
		if !numbers && !isArrayOfStrings(a) {
			return nil, &Error{Code: "D3070", Index: 1.0}
		}
		st := c.env.state
		swap = func(x, y any) (bool, error) {
			err := st.tick()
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
			r, err := c.call(comparator, x, y)
			if err != nil {
				return false, err
			}
			return jsTruthy(r), nil
		}
	}
	sorted, err := mergeSort(a.Items, swap)
	if err != nil {
		return nil, err
	}
	return &Array{Items: sorted}, nil
}

func fnShuffle(_ *callCtx, args []any) (any, error) {
	a := arrayArg(args)
	if a == nil {
		return nil, nil
	}
	if len(a.Items) <= 1 {
		return a, nil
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
				err := st.tick()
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
		results.push(it)
	}
	return results, nil
}

func fnBase64Encode(_ *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	units := utf16.Encode([]rune(s))
	b := make([]byte, len(units))
	for i, u := range units {
		b[i] = byte(u & 0xFF) // Buffer.from(str, "binary") keeps the low byte
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

func fnBase64Decode(_ *callCtx, args []any) (any, error) {
	s, ok := strArg(args, 0)
	if !ok {
		return nil, nil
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
	return func(_ *callCtx, args []any) (any, error) {
		s, ok := strArg(args, 0)
		if !ok {
			return nil, nil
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
	ast, err := parse(expr)
	if err != nil {
		inner := asError(err)
		return nil, &Error{Code: "D3120", Value: inner.Message, Err: evalCause(inner)}
	}
	result, err := evaluate(ast, input, c.env)
	if err != nil {
		inner := asError(err)
		if inner == nil {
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
	s, err := stringValue(c.env.state, v, false)
	if err != nil {
		return nil, err
	}
	return DecodeJSON([]byte(s))
}
