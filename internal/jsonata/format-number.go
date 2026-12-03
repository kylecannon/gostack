package jsonata

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// $formatNumber, ported from functions.js. Pictures are handled as runes.

type numberPictureParts struct {
	prefix, suffix, activePart, mantissaPart string
	exponentPart                             *string
	integerPart, fractionalPart, subpicture  string
}

type numberPicture struct {
	integerPartGroupingPositions    []int
	regularGrouping                 int
	minimumIntegerPartSize          int
	scalingFactor                   int
	prefix                          string
	fractionalPartGroupingPositions []int
	minimumFactionalPartSize        int
	maximumFactionalPartSize        int
	minimumExponentSize             int
	suffix                          string
	picture                         string
}

type numberFormat struct {
	props       map[string]string
	digitFamily []rune
	activeChars []rune
}

func (f *numberFormat) prop(name string) string { return f.props[name] }

func (f *numberFormat) isDigit(r rune) bool { return slices.Contains(f.digitFamily, r) }

func firstRune(s string) rune {
	for _, r := range s {
		return r
	}
	return -1
}

func runeIndex(s, sub string) int {
	before, _, ok := strings.Cut(s, sub)
	if !ok {
		return -1
	}
	return len([]rune(before))
}

func runeLastIndex(s, sub string) int {
	before, _, ok := strings.CutLast(s, sub)
	if !ok {
		return -1
	}
	return len([]rune(before))
}

func runeIndexFrom(s, sub string, from int) int {
	r := []rune(s)
	if from > len(r) {
		return -1
	}
	i := strings.Index(string(r[from:]), sub)
	if i < 0 {
		return -1
	}
	return from + len([]rune(string(r[from:])[:i]))
}

func runeSub(s string, from, to int) string {
	r := []rune(s)
	from = max(0, min(from, len(r)))
	to = max(0, min(to, len(r)))
	if from > to {
		from, to = to, from
	}
	return string(r[from:to])
}

func runeAt(s string, i int) rune {
	r := []rune(s)
	if i < 0 || i >= len(r) {
		return -1
	}
	return r[i]
}

func (f *numberFormat) isActive(r rune) bool { return slices.Contains(f.activeChars, r) }

func (f *numberFormat) splitParts(sub string) numberPictureParts {
	runes := []rune(sub)
	exp := firstRune(f.prop("exponent-separator"))
	prefix := ""
	for i, ch := range runes {
		if f.isActive(ch) && ch != exp {
			prefix = string(runes[:i])
			break
		}
	}
	suffix := ""
	for i, ch := range slices.Backward(runes) {
		if f.isActive(ch) && ch != exp {
			suffix = string(runes[i+1:])
			break
		}
	}
	pl, sl := len([]rune(prefix)), len([]rune(suffix))
	activePart := runeSub(sub, pl, len(runes)-sl)
	var mantissaPart string
	var exponentPart *string
	exponentPosition := runeIndexFrom(sub, f.prop("exponent-separator"), pl)
	if exponentPosition == -1 || exponentPosition > len(runes)-sl {
		mantissaPart = activePart
	} else {
		mantissaPart = runeSub(activePart, 0, exponentPosition)
		e := runeSub(activePart, exponentPosition+1, len([]rune(activePart)))
		exponentPart = &e
	}
	var integerPart, fractionalPart string
	decimalPosition := runeIndex(mantissaPart, f.prop("decimal-separator"))
	if decimalPosition == -1 {
		integerPart = mantissaPart
		fractionalPart = suffix
	} else {
		integerPart = runeSub(mantissaPart, 0, decimalPosition)
		fractionalPart = runeSub(mantissaPart, decimalPosition+1, len([]rune(mantissaPart)))
	}
	return numberPictureParts{prefix, suffix, activePart, mantissaPart, exponentPart, integerPart, fractionalPart, sub}
}

func (f *numberFormat) countDigits(s string, orOptional bool) int {
	digit := firstRune(f.prop("digit"))
	n := 0
	for _, ch := range s {
		if f.isDigit(ch) || orOptional && ch == digit {
			n++
		}
	}
	return n
}

func (f *numberFormat) validate(parts numberPictureParts) error {
	code := ""
	sub := parts.subpicture
	dsep := f.prop("decimal-separator")
	gsep := f.prop("grouping-separator")
	percent := f.prop("percent")
	permille := f.prop("per-mille")
	decimalPos := runeIndex(sub, dsep)
	if decimalPos != runeLastIndex(sub, dsep) {
		code = "D3081"
	}
	if runeIndex(sub, percent) != runeLastIndex(sub, percent) {
		code = "D3082"
	}
	if runeIndex(sub, permille) != runeLastIndex(sub, permille) {
		code = "D3083"
	}
	if runeIndex(sub, percent) != -1 && runeIndex(sub, permille) != -1 {
		code = "D3084"
	}
	if f.countDigits(parts.mantissaPart, true) == 0 {
		code = "D3085"
	}
	for _, ch := range parts.activePart {
		if !f.isActive(ch) {
			code = "D3086"
		}
	}
	g := firstRune(gsep)
	if decimalPos != -1 {
		if runeAt(sub, decimalPos-1) == g || runeAt(sub, decimalPos+1) == g {
			code = "D3087"
		}
	} else if ip := []rune(parts.integerPart); len(ip) > 0 && ip[len(ip)-1] == g {
		code = "D3088"
	}
	if strings.Contains(sub, gsep+gsep) {
		code = "D3089"
	}
	digit := f.prop("digit")
	integer := parts.integerPart
	if pos := runeIndex(integer, digit); pos != -1 && f.countDigits(runeSub(integer, 0, pos), false) > 0 {
		code = "D3090"
	}
	frac := parts.fractionalPart
	if pos := runeLastIndex(frac, digit); pos != -1 && f.countDigits(runeSub(frac, pos, len([]rune(frac))), false) > 0 {
		code = "D3091"
	}
	if parts.exponentPart != nil {
		ep := *parts.exponentPart
		if ep != "" && (runeIndex(sub, percent) != -1 || runeIndex(sub, permille) != -1) {
			code = "D3092"
		}
		nonDigit := false
		for _, ch := range ep {
			if !f.isDigit(ch) {
				nonDigit = true
			}
		}
		if ep == "" || nonDigit {
			code = "D3093"
		}
	}
	if code != "" {
		return &Error{Code: code}
	}
	return nil
}

func gcd(a, b int) int {
	if b == 0 {
		return a
	}
	return gcd(b, a%b)
}

func (f *numberFormat) analyse(st *evalState, parts numberPictureParts) numberPicture {
	gsep := f.prop("grouping-separator")
	groupingPositions := func(part string, toLeft bool) []int {
		var positions []int
		pos := runeIndex(part, gsep)
		for pos != -1 {
			// Each separator rescans the part, so a picture with many
			// of them is quadratic in its length.
			must(st.work(1 + (len(part)+len(parts.integerPart))>>6))
			var side string
			if toLeft {
				side = runeSub(part, 0, pos)
			} else {
				side = runeSub(part, pos, len([]rune(part)))
			}
			positions = append(positions, f.countDigits(side, true))
			// functions.js searches integerPart here for both parts.
			pos = runeIndexFrom(parts.integerPart, gsep, pos+1)
		}
		return positions
	}
	integerPositions := groupingPositions(parts.integerPart, false)
	regular := func(indexes []int) int {
		if len(indexes) == 0 {
			return 0
		}
		factor := indexes[0]
		for _, i := range indexes[1:] {
			factor = gcd(factor, i)
		}
		for index := 1; index <= len(indexes); index++ {
			must(st.work(1 + len(indexes)>>6))
			if !slices.Contains(indexes, index*factor) {
				return 0
			}
		}
		return factor
	}
	p := numberPicture{
		integerPartGroupingPositions:    integerPositions,
		regularGrouping:                 regular(integerPositions),
		fractionalPartGroupingPositions: groupingPositions(parts.fractionalPart, true),
		prefix:                          parts.prefix,
		suffix:                          parts.suffix,
		picture:                         parts.subpicture,
	}
	p.minimumIntegerPartSize = f.countDigits(parts.integerPart, false)
	p.scalingFactor = p.minimumIntegerPartSize
	p.minimumFactionalPartSize = f.countDigits(parts.fractionalPart, false)
	p.maximumFactionalPartSize = f.countDigits(parts.fractionalPart, true)
	exponentPresent := parts.exponentPart != nil
	if p.minimumIntegerPartSize == 0 && p.maximumFactionalPartSize == 0 {
		if exponentPresent {
			p.minimumFactionalPartSize = 1
			p.maximumFactionalPartSize = 1
		} else {
			p.minimumIntegerPartSize = 1
		}
	}
	if exponentPresent && p.minimumIntegerPartSize == 0 && strings.Contains(parts.integerPart, f.prop("digit")) {
		p.minimumIntegerPartSize = 1
	}
	if p.minimumIntegerPartSize == 0 && p.minimumFactionalPartSize == 0 {
		p.minimumFactionalPartSize = 1
	}
	if exponentPresent {
		p.minimumExponentSize = f.countDigits(*parts.exponentPart, false)
	}
	return p
}

func fnFormatNumber(c *callCtx, args []any) (any, error) {
	value, ok := numArg(args, 0)
	if !ok {
		return nil, nil
	}
	st := c.env.state
	picture, _ := strArg(args, 1)
	props := map[string]string{
		"decimal-separator":  ".",
		"grouping-separator": ",",
		"exponent-separator": "e",
		"infinity":           "Infinity",
		"minus-sign":         "-",
		"NaN":                "NaN",
		"percent":            "%",
		"per-mille":          "‰",
		"zero-digit":         "0",
		"digit":              "#",
		"pattern-separator":  ";",
	}
	if o, ok := arg(args, 2).(*Object); ok {
		for _, k := range o.keys {
			err := st.tick()
			if err != nil {
				return nil, err
			}
			props[k], err = textOf(st, o.vals[k])
			if err != nil {
				return nil, err
			}
		}
	}
	// The option strings can each be as long as MaxLength allows, and the
	// picture analysis below searches and joins them, so that work and
	// what it copies count against the timeout and the memory budget.
	options := 0
	for _, v := range props {
		options += len(v)
	}
	err := st.charge(4*options, "D2017")
	if err != nil {
		return nil, err
	}
	f := &numberFormat{props: props}
	zero := firstRune(props["zero-digit"])
	for i := range rune(10) {
		f.digitFamily = append(f.digitFamily, zero+i)
	}
	f.activeChars = append(slices.Clone(f.digitFamily),
		firstRune(props["decimal-separator"]), firstRune(props["exponent-separator"]),
		firstRune(props["grouping-separator"]), firstRune(props["digit"]), firstRune(props["pattern-separator"]))

	if utf8.RuneCountInString(picture) > maxPictureLength {
		return nil, pictureTooLong()
	}
	subPictures := strings.Split(picture, props["pattern-separator"])
	if len(subPictures) > 2 {
		return nil, &Error{Code: "D3080"}
	}
	parts := make([]numberPictureParts, len(subPictures))
	for i, s := range subPictures {
		parts[i] = f.splitParts(s)
	}
	for _, p := range parts {
		err = f.validate(p)
		if err != nil {
			return nil, err
		}
	}
	variables := make([]numberPicture, 0, len(parts)+1)
	for _, p := range parts {
		variables = append(variables, f.analyse(st, p))
	}
	if len(variables) == 1 {
		neg := variables[0]
		neg.prefix = props["minus-sign"] + neg.prefix
		variables = append(variables, neg)
	}
	if math.IsNaN(value) {
		return props["NaN"], nil
	}
	pic := variables[0]
	if value < 0 {
		pic = variables[1]
	}
	adjusted := value
	switch {
	case strings.Contains(pic.picture, props["percent"]):
		adjusted = value * 100
	case strings.Contains(pic.picture, props["per-mille"]):
		adjusted = value * 1000
	default:
	}
	if math.IsInf(adjusted, 0) {
		return pic.prefix + props["infinity"] + pic.suffix, nil
	}

	mantissa := decimalDigits(adjusted)
	hasExponent := pic.minimumExponentSize != 0
	exponent := 0
	if hasExponent {
		if mantissa.digits != "0" {
			exponent = len(mantissa.digits) + mantissa.exponent - pic.scalingFactor
		}
		mantissa.exponent -= exponent
	}
	rounded := roundDecimalDigits(mantissa, pic.maximumFactionalPartSize)
	if hasExponent && rounded.digits != "0" && len(rounded.digits)+rounded.exponent > pic.scalingFactor {
		shifted := decimal{digits: rounded.digits, exponent: rounded.exponent - 1}
		rounded = roundDecimalDigits(shifted, pic.maximumFactionalPartSize)
		exponent++
	}
	// Each step below copies the whole number string, which holds the
	// decimal separator however long it is, and most convert it to runes on
	// the way: charged as five bytes for each of its bytes, and checked
	// against MaxLength as it grows.
	copySV := func(sv string, grow int) error {
		cerr := st.checkString(len(sv) + grow)
		if cerr == nil {
			cerr = st.charge(5*len(sv)+grow, "D2017")
		}
		return cerr
	}
	makeString := func(s string) string {
		if zero == '0' {
			return s
		}
		var b strings.Builder
		for _, d := range s {
			if d >= '0' && d <= '9' {
				b.WriteRune(f.digitFamily[d-'0'])
			} else {
				b.WriteRune(d)
			}
		}
		return b.String()
	}
	dsep := props["decimal-separator"]
	gsep := props["grouping-separator"]
	zs := string(zero)
	sv := makeString(decimalDigitsToString(rounded, pic.maximumFactionalPartSize))
	err = copySV(sv, len(dsep))
	if err != nil {
		return nil, err
	}
	if !strings.Contains(sv, ".") {
		sv += dsep
	} else {
		sv = strings.Replace(sv, ".", dsep, 1)
	}
	for strings.HasPrefix(sv, zs) {
		sv = sv[len(zs):]
	}
	for strings.HasSuffix(sv, zs) {
		sv = sv[:len(sv)-len(zs)]
	}
	err = copySV(sv, 0)
	if err != nil {
		return nil, err
	}
	decimalPos := runeIndex(sv, dsep)
	padLeft := pic.minimumIntegerPartSize - decimalPos
	padRight := pic.minimumFactionalPartSize - (len([]rune(sv)) - decimalPos - 1)
	if padLeft > 0 {
		err = copySV(sv, padLeft*len(zs))
		if err != nil {
			return nil, err
		}
		sv = strings.Repeat(zs, padLeft) + sv
	}
	if padRight > 0 {
		err = copySV(sv, padRight*len(zs))
		if err != nil {
			return nil, err
		}
		sv += strings.Repeat(zs, padRight)
	}
	insert := func(s string, at int, ins string) (string, error) {
		ierr := copySV(s, len(ins))
		if ierr != nil {
			return "", ierr
		}
		r := []rune(s)
		at = max(0, min(at, len(r)))
		return string(r[:at]) + ins + string(r[at:]), nil
	}
	err = copySV(sv, 0)
	if err != nil {
		return nil, err
	}
	decimalPos = runeIndex(sv, dsep)
	if pic.regularGrouping > 0 {
		groupCount := int(math.Floor(float64(decimalPos-1) / float64(pic.regularGrouping)))
		for group := 1; group <= groupCount; group++ {
			sv, err = insert(sv, decimalPos-group*pic.regularGrouping, gsep)
			if err != nil {
				return nil, err
			}
		}
	} else {
		for _, pos := range pic.integerPartGroupingPositions {
			if decimalPos > pos {
				sv, err = insert(sv, decimalPos-pos, gsep)
				if err != nil {
					return nil, err
				}
				decimalPos++
			}
		}
	}
	err = copySV(sv, 0)
	if err != nil {
		return nil, err
	}
	decimalPos = runeIndex(sv, dsep)
	for _, pos := range pic.fractionalPartGroupingPositions {
		sv, err = insert(sv, pos+decimalPos+1, gsep)
		if err != nil {
			return nil, err
		}
	}
	err = copySV(sv, 0)
	if err != nil {
		return nil, err
	}
	decimalPos = runeIndex(sv, dsep)
	if !strings.Contains(pic.picture, dsep) || decimalPos == len([]rune(sv))-1 {
		r := []rune(sv)
		sv = string(r[:len(r)-1])
	}
	if hasExponent {
		se := makeString(strconv.Itoa(abs(exponent)))
		if pad := pic.minimumExponentSize - len([]rune(se)); pad > 0 {
			se = strings.Repeat(zs, pad) + se
		}
		minus := ""
		if exponent < 0 {
			minus = props["minus-sign"]
		}
		sv += props["exponent-separator"] + minus + se
	}
	err = copySV(sv, len(pic.prefix)+len(pic.suffix))
	if err != nil {
		return nil, err
	}
	return pic.prefix + sv + pic.suffix, nil
}

func abs(i int) int {
	if i < 0 {
		return -i
	}
	return i
}
