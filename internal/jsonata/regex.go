package jsonata

import (
	"cmp"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// jsRegex is a regular expression literal, translated from JavaScript
// syntax to RE2. Lookaround and backreferences have no RE2 form, so an
// expression that uses them fails to compile.
type jsRegex struct {
	source string
	flags  string
	re     *regexp.Regexp
	// contextual is set when a match depends on the text before the start
	// of the search (^, \b, \B), so a search from an offset cannot run on
	// the rest of the string alone.
	contextual bool
}

// jsSpace is JavaScript's \s.
const jsSpace = `\t\n\x{0B}\f\r \x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}\x{FEFF}`

// jsNonSpace is JavaScript's \S as ranges, the complement of jsSpace, for
// use inside a character class, where RE2 cannot nest a negated class.
const jsNonSpace = `\x00-\x08\x0E-\x1F\x21-\x9F\x{A1}-\x{167F}\x{1681}-\x{1FFF}\x{200B}-\x{2027}` +
	`\x{202A}-\x{202E}\x{2030}-\x{205E}\x{2060}-\x{2FFF}\x{3001}-\x{FEFE}\x{FF00}-\x{10FFFF}`

func compileJSRegex(pattern, flags string) (*jsRegex, *Error) {
	translated, contextual, ok := translateRegex(pattern)
	prefix := ""
	if strings.Contains(flags, "i") {
		prefix += "i"
	}
	if strings.Contains(flags, "m") {
		prefix += "m"
	}
	if prefix != "" {
		translated = "(?" + prefix + ")" + translated
	}
	var re *regexp.Regexp
	var err error
	if ok {
		re, err = regexp.Compile(translated)
	}
	if !ok || err != nil {
		return nil, &Error{Code: "S0303", Value: pattern}
	}
	return &jsRegex{source: pattern, flags: flags, re: re, contextual: contextual}, nil
}

// translateRegex rewrites a JavaScript pattern into RE2 syntax. It reports
// false for constructs RE2 cannot express.
func translateRegex(p string) (string, bool, bool) {
	var b strings.Builder
	contextual := false
	inClass := false
	classStart := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '\\':
			if i+1 >= len(p) {
				return "", false, false
			}
			i++
			e := p[i]
			switch e {
			case 'd', 'D', 'w', 'W', 'n', 'r', 't', 'f', 'v':
				b.WriteByte('\\')
				b.WriteByte(e)
			case 's':
				if inClass {
					b.WriteString(jsSpace)
				} else {
					b.WriteString("[" + jsSpace + "]")
				}
			case 'S':
				if inClass {
					b.WriteString(jsNonSpace)
				} else {
					b.WriteString("[^" + jsSpace + "]")
				}
			case 'b':
				if inClass {
					b.WriteString(`\x08`)
				} else {
					b.WriteString(`\b`)
					contextual = true
				}
			case 'B':
				b.WriteString(`\B`)
				contextual = true
			case 'u':
				if i+4 < len(p) && isHex(p[i+1:i+5]) {
					b.WriteString(`\x{` + p[i+1:i+5] + `}`)
					i += 4
				} else {
					b.WriteByte('u')
				}
			case 'x':
				if i+2 < len(p) && isHex(p[i+1:i+3]) {
					b.WriteString(`\x` + p[i+1:i+3])
					i += 2
				} else {
					b.WriteByte('x')
				}
			case 'c':
				if i+1 < len(p) && isLetter(p[i+1]) {
					b.WriteString(`\x{` + hex2(p[i+1]%32) + `}`)
					i++
				} else {
					b.WriteString(`\\c`)
				}
			case '0':
				b.WriteString(`\x00`)
			case 'k':
				return "", false, false
			default:
				if e >= '1' && e <= '9' {
					return "", false, false
				}
				if e < utf8.RuneSelf && !isAlnum(e) {
					b.WriteByte('\\')
					b.WriteByte(e)
				} else {
					_, size := utf8.DecodeRuneInString(p[i:])
					b.WriteString(regexp.QuoteMeta(p[i : i+size]))
					i += size - 1
				}
			}
			classStart = false
		case inClass:
			if c == ']' && !classStart {
				inClass = false
			}
			if c == '[' {
				b.WriteString(`\[`)
			} else {
				b.WriteByte(c)
			}
			classStart = false
		case c == '[':
			switch {
			case strings.HasPrefix(p[i:], "[^]"):
				b.WriteString(`(?s:.)`)
				i += 2
			case strings.HasPrefix(p[i:], "[]"):
				b.WriteString(`[^\x00-\x{10FFFF}]`)
				i++
			default:
				inClass = true
				b.WriteByte('[')
				if i+1 < len(p) && p[i+1] == '^' {
					b.WriteByte('^')
					i++
				}
				classStart = true
				if i+1 < len(p) && p[i+1] == ']' {
					b.WriteString(`\]`)
					i++
					classStart = false
				}
			}
		case c == '.':
			b.WriteString(`[^\n\r\x{2028}\x{2029}]`)
		case c == '^':
			contextual = true
			b.WriteByte(c)
		case c == '(':
			if strings.HasPrefix(p[i:], "(?=") || strings.HasPrefix(p[i:], "(?!") ||
				strings.HasPrefix(p[i:], "(?<=") || strings.HasPrefix(p[i:], "(?<!") {
				return "", false, false
			}
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), contextual, true
}

func isHex(s string) bool {
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func isAlnum(c byte) bool { return isLetter(c) || c >= '0' && c <= '9' || c == '_' }

func hex2(v byte) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[v>>4], digits[v&15]})
}

// u16 indexes a string by UTF-16 code unit, as JavaScript does.
type u16 struct {
	s       string
	ascii   bool
	offsets []int // byte offset of each code unit, plus one past the end
}

// newU16 indexes s, charging st for the offsets a string past ASCII needs:
// eight bytes for each byte of s, at most.
func newU16(st *evalState, s string) (*u16, error) {
	err := st.work(len(s) >> 12)
	if err != nil {
		return nil, err
	}
	u := &u16{s: s, ascii: isASCII(s)}
	if u.ascii {
		return u, nil
	}
	err = st.charge(8*(len(s)+1), "D2017")
	if err != nil {
		return nil, err
	}
	u.offsets = make([]int, 0, len(s)+1)
	for i, r := range s {
		u.offsets = append(u.offsets, i)
		if r >= 0x10000 {
			u.offsets = append(u.offsets, i)
		}
	}
	u.offsets = append(u.offsets, len(s))
	return u, nil
}

func (u *u16) length() int {
	if u.ascii {
		return len(u.s)
	}
	return len(u.offsets) - 1
}

// byteAt is the byte offset of code unit i, clamped to the string.
func (u *u16) byteAt(i int) int {
	i = max(0, min(i, u.length()))
	if u.ascii {
		return i
	}
	return u.offsets[i]
}

// unitAt is the code unit index of byte offset b.
func (u *u16) unitAt(b int) int {
	if u.ascii {
		return b
	}
	lo, hi := 0, len(u.offsets)-1
	for lo < hi {
		mid := (lo + hi) / 2
		if u.offsets[mid] < b {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// substring is String.prototype.substring on code unit indices.
func (u *u16) substring(from, to int) string {
	if from > to {
		from, to = to, from
	}
	return u.s[u.byteAt(from):u.byteAt(to)]
}

// regexSearch is one string searched by one regex literal. The match a
// matcher returns and every next() after it share it, so that walking all
// the matches indexes the string once rather than once per match.
type regexSearch struct {
	re   *jsRegex
	expr *node
	st   *evalState
	str  string
	u    *u16
	// all is every match of a contextual pattern, found on the first
	// search past the start and kept for the ones after it.
	all     [][]int
	allDone bool
}

// exec finds the first match at or after byte offset from, as RegExp.exec
// with lastIndex does. It returns the submatch byte offsets. The search is
// counted as work for st, one tick for each 4 KiB it may scan.
func (rs *regexSearch) exec(from int) ([]int, error) {
	err := rs.st.work((len(rs.str) - from) >> 12)
	if err != nil {
		return nil, err
	}
	if from == 0 {
		return rs.re.re.FindStringSubmatchIndex(rs.str), nil
	}
	if !rs.re.contextual {
		loc := rs.re.re.FindStringSubmatchIndex(rs.str[from:])
		for i := range loc {
			if loc[i] >= 0 {
				loc[i] += from
			}
		}
		return loc, nil
	}
	if !rs.allDone {
		// Finding all matches allocates, for each, its offsets, two for the
		// whole match and each group, and the search's own copies of them:
		// measured at 143 bytes with no group and 16 more for each group.
		// The search stops one match past what the budget left holds, so
		// that the charge below fails before the list outgrows it.
		perMatch := 160 + 16*(rs.re.re.NumSubexp()+1)
		limit := -1
		if left := rs.st.left(); left >= 0 {
			limit = left/perMatch + 1
		}
		rs.all = rs.re.re.FindAllStringSubmatchIndex(rs.str, limit)
		rs.allDone = true
		n := min(len(rs.all), math.MaxInt/perMatch)
		err = rs.st.charge(n*perMatch, "D2015")
		if err != nil {
			return nil, err
		}
	}
	i, _ := slices.BinarySearchFunc(rs.all, from, func(loc []int, from int) int {
		return cmp.Compare(loc[0], from)
	})
	if i < len(rs.all) {
		return rs.all[i], nil
	}
	return nil, nil
}

// match is the matcher's result for a search from code unit fromIndex:
// {match, start, end, groups, next}, or nil when nothing matches. What it
// builds is charged to rs.st.
func (rs *regexSearch) match(fromIndex int) (any, error) {
	if fromIndex > rs.u.length() {
		return nil, nil
	}
	loc, err := rs.exec(rs.u.byteAt(fromIndex))
	if err != nil || loc == nil {
		return nil, err
	}
	// The match object, an item for the whole match and each group, and
	// the next function with its closure, about ten items' worth.
	err = rs.st.chargeObject(5)
	if err == nil {
		err = rs.st.chargeItems(len(loc)/2 + 10)
	}
	if err != nil {
		return nil, err
	}
	str := rs.str
	start, end := rs.u.unitAt(loc[0]), rs.u.unitAt(loc[1])
	groups := &Array{Items: []any{}}
	for g := 1; g < len(loc)/2; g++ {
		if loc[2*g] < 0 {
			groups.push(nil)
		} else {
			groups.push(str[loc[2*g]:loc[2*g+1]])
		}
	}
	result := newObjectCap(5)
	result.Set("match", str[loc[0]:loc[1]])
	result.Set("start", float64(start))
	result.Set("end", float64(end))
	result.Set("groups", groups)
	lastIndex := end
	result.Set("next", &goFunc{fn: func([]any) (any, error) {
		if lastIndex >= rs.u.length() {
			return nil, nil
		}
		next, err := rs.match(lastIndex)
		if err != nil {
			return nil, err
		}
		if o, ok := next.(*Object); ok {
			if m, _ := o.Get("match"); m == "" {
				e := &Error{Code: "D1004", Value: rs.re.source}
				e.setPosition(rs.expr.position)
				return nil, e
			}
		}
		return next, nil
	}})
	return result, nil
}

// evaluateRegex is the matcher function a regex literal evaluates to:
// called with a string, it returns the first match as {match, start, end,
// groups, next}. Its searches tick st and what they build is charged to
// st, the state of the evaluation the literal is evaluated in.
func evaluateRegex(expr *node, st *evalState) any {
	re, _ := expr.value.(*jsRegex)
	return &goFunc{
		arity:  2,
		params: []string{"str", "fromIndex"},
		fn: func(args []any) (any, error) {
			str := rawString(argAt(args, 0))
			from := 0
			if f, ok := argAt(args, 1).(float64); ok && f > 0 {
				// Past any string's length, so the search finds nothing
				// rather than converting an out-of-range float.
				from = int(min(f, math.MaxInt32))
			}
			u, err := newU16(st, str)
			if err != nil {
				return nil, err
			}
			rs := &regexSearch{re: re, expr: expr, st: st, str: str, u: u}
			return rs.match(from)
		},
	}
}

// decodeUTF16 turns code units into a string. A lone surrogate is kept as
// its three-byte WTF-8 form, so that the URL functions can still refuse it
// as JavaScript does.
func decodeUTF16(units []uint16) string {
	var b strings.Builder
	for i := 0; i < len(units); i++ {
		u := units[i]
		switch {
		case utf16.IsSurrogate(rune(u)) && u < 0xDC00 && i+1 < len(units) && units[i+1] >= 0xDC00 && units[i+1] < 0xE000:
			b.WriteRune(utf16.DecodeRune(rune(u), rune(units[i+1])))
			i++
		case utf16.IsSurrogate(rune(u)):
			b.WriteByte(byte((0xE0 | u>>12) & 0xFF))
			b.WriteByte(byte((0x80 | u>>6&0x3F) & 0xFF))
			b.WriteByte(byte((0x80 | u&0x3F) & 0xFF))
		default:
			b.WriteRune(rune(u))
		}
	}
	return b.String()
}

// encodeUTF16 is the inverse of decodeUTF16: a WTF-8 surrogate becomes the
// one code unit it stands for.
func encodeUTF16(s string) []uint16 {
	units := make([]uint16, 0, len(s))
	for i := 0; i < len(s); {
		if isSurrogateAt(s, i) {
			units = append(units, uint16(s[i]&0x0F)<<12|uint16(s[i+1]&0x3F)<<6|uint16(s[i+2]&0x3F))
			i += 3
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		units = utf16.AppendRune(units, r)
		i += size
	}
	return units
}

// hasLoneSurrogate reports whether s holds a WTF-8 encoded surrogate.
func hasLoneSurrogate(s string) bool {
	for i := 0; i+2 < len(s); i++ {
		if s[i] == 0xED && s[i+1] >= 0xA0 && s[i+1] <= 0xBF {
			return true
		}
	}
	return false
}
