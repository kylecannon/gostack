package jsonata

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Integer and date/time pictures, ported from datetime.js. Strings are
// handled as runes where datetime.js uses UTF-16 units.

var (
	fewWords = []string{
		"Zero", "One", "Two", "Three", "Four", "Five", "Six", "Seven", "Eight", "Nine", "Ten",
		"Eleven", "Twelve", "Thirteen", "Fourteen", "Fifteen", "Sixteen", "Seventeen", "Eighteen",
		"Nineteen",
	}
	ordinalWords = []string{
		"Zeroth", "First", "Second", "Third", "Fourth", "Fifth", "Sixth", "Seventh", "Eighth",
		"Ninth", "Tenth", "Eleventh", "Twelfth", "Thirteenth", "Fourteenth", "Fifteenth",
		"Sixteenth", "Seventeenth", "Eighteenth", "Nineteenth",
	}
	decadeWords = []string{"Twenty", "Thirty", "Forty", "Fifty", "Sixty", "Seventy", "Eighty", "Ninety", "Hundred"}
	magnitudes  = []string{"Thousand", "Million", "Billion", "Trillion"}
)

// integerDigits is the number of decimal digits in a non-negative integer.
func integerDigits(num float64) int {
	return len(decimalDigitsToString(decimalDigits(num), 0))
}

func numberToWords(value float64, ordinal bool) string {
	if math.IsNaN(value) {
		return ""
	}
	var lookup func(num float64, prev, ord bool) string
	lookup = func(num float64, prev, ord bool) string {
		words := ""
		switch {
		case num <= 19:
			if prev {
				words = " and "
			}
			if ord {
				words += ordinalWords[int(num)]
			} else {
				words += fewWords[int(num)]
			}
		case num < 100:
			tens := int(math.Floor(num / 10))
			remainder := math.Mod(num, 10)
			if prev {
				words = " and "
			}
			words += decadeWords[tens-2]
			if remainder > 0 {
				words += "-" + lookup(remainder, false, ord)
			} else if ord {
				words = words[:len(words)-1] + "ieth"
			}
		case num < 1000:
			hundreds := int(math.Floor(num / 100))
			remainder := math.Mod(num, 100)
			if prev {
				words = ", "
			}
			words += fewWords[hundreds] + " Hundred"
			if remainder > 0 {
				words += lookup(remainder, true, ord)
			} else if ord {
				words += "th"
			}
		default:
			mag := min((integerDigits(num)-1)/3, len(magnitudes))
			factor := math.Pow(10, float64(mag*3))
			mant := math.Floor(num / factor)
			// The conversion rounds the product, so the compiler cannot fuse
			// this into one multiply-subtract, which JavaScript never does.
			remainder := num - float64(mant*factor)
			if prev {
				words = ", "
			}
			words += lookup(mant, false, false) + " " + magnitudes[mag-1]
			if remainder > 0 {
				words += lookup(remainder, true, ord)
			} else if ord {
				words += "th"
			}
		}
		return words
	}
	return lookup(value, false, ordinal)
}

// wordValues maps each lower-case number word to its value; wordsByInitial
// lists the upper-case words by their first letter, in the reference's order.
var wordValues, wordsByInitial = wordTables()

func wordTables() (map[string]float64, map[rune][]string) {
	values := map[string]float64{}
	byInitial := map[rune][]string{}
	var order []string
	add := func(w string, v float64) {
		if _, ok := values[w]; !ok {
			order = append(order, w)
		}
		values[w] = v
	}
	for i, w := range fewWords {
		add(strings.ToLower(w), float64(i))
	}
	for i, w := range ordinalWords {
		add(strings.ToLower(w), float64(i))
	}
	for i, w := range decadeWords {
		lw := strings.ToLower(w)
		add(lw, float64((i+2)*10))
		add(lw[:len(w)-1]+"ieth", float64((i+2)*10))
	}
	add("hundredth", 100)
	for i, w := range magnitudes {
		lw := strings.ToLower(w)
		v := math.Pow(10, float64((i+1)*3))
		add(lw, v)
		add(lw+"th", v)
	}
	for _, w := range append(order, "and") {
		upper := strings.ToUpper(w)
		initial := rune(upper[0])
		byInitial[initial] = append(byInitial[initial], upper)
	}
	return values, byInitial
}

// wordSeparator is the length of the separator that starts at s[i], or 0:
// the first of ,\s and \sand\s and [\s\\-] that matches there, \s being
// RE2's [\t\n\f\r ].
func wordSeparator(s string, i int) int {
	space := func(j int) bool {
		if j >= len(s) {
			return false
		}
		switch s[j] {
		case '\t', '\n', '\f', '\r', ' ':
			return true
		}
		return false
	}
	switch {
	case s[i] == ',' && space(i+1):
		return 2
	case space(i) && strings.HasPrefix(s[i+1:], "and") && space(i+4):
		return 5
	case space(i) || s[i] == '\\' || s[i] == '-':
		return 1
	}
	return 0
}

// wordsToNumber reads text as English number words, split where
// ,\s|\sand\s|[\s\\-] matches as jsonata-js splits it. It ticks st for each
// word.
func wordsToNumber(st *evalState, text string) float64 {
	segs := []float64{0}
	start := 0
	for i := 0; ; {
		sep := 0
		if i < len(text) {
			sep = wordSeparator(text, i)
			if sep == 0 {
				i++
				continue
			}
		}
		st.mustTick()
		part := text[start:i]
		value, ok := wordValues[part]
		if !ok {
			value = math.NaN()
		}
		if ok && value < 100 {
			top := segs[len(segs)-1]
			segs = segs[:len(segs)-1]
			if top >= 1000 {
				segs = append(segs, top)
				top = 0
			}
			segs = append(segs, top+value)
		} else {
			segs[len(segs)-1] *= value
		}
		if i == len(text) {
			break
		}
		i += sep
		start = i
	}
	result := 0.0
	for _, s := range segs {
		result += s
	}
	return result
}

var romanNumerals = []struct {
	value   float64
	numeral string
}{
	{1000, "m"},
	{900, "cm"},
	{500, "d"},
	{400, "cd"},
	{100, "c"},
	{90, "xc"},
	{50, "l"},
	{40, "xl"},
	{10, "x"},
	{9, "ix"},
	{5, "v"},
	{4, "iv"},
	{1, "i"},
}

const maxRoman = 1e7

var romanValues = map[rune]float64{'M': 1000, 'D': 500, 'C': 100, 'L': 50, 'X': 10, 'V': 5, 'I': 1}

func decimalToRoman(value float64) string {
	var b strings.Builder
	for _, n := range romanNumerals {
		count := math.Floor(value / n.value)
		if count > 0 {
			b.WriteString(strings.Repeat(n.numeral, int(count)))
			value -= count * n.value
		}
	}
	return b.String()
}

func romanToDecimal(roman string) float64 {
	decimal := 0.0
	maxValue := 1.0
	runes := []rune(roman)
	for _, r := range slices.Backward(runes) {
		value, ok := romanValues[r]
		if !ok {
			return math.NaN()
		}
		if value < maxValue {
			decimal -= value
		} else {
			maxValue = value
			decimal += value
		}
	}
	return decimal
}

func decimalToLetters(value float64, aChar rune) string {
	var letters []rune
	for value > 0 {
		letters = append([]rune{rune(math.Mod(value-1, 26)) + aChar}, letters...)
		value = math.Floor((value - 1) / 26)
	}
	return string(letters)
}

func lettersToDecimal(letters string, aChar rune) float64 {
	units := []rune(letters)
	decimal := 0.0
	for i := range units {
		decimal += float64(units[len(units)-i-1]-aChar+1) * math.Pow(26, float64(i))
	}
	return decimal
}

const (
	fmtDecimal  = "decimal"
	fmtLetters  = "letters"
	fmtRoman    = "roman"
	fmtWords    = "words"
	fmtSequence = "sequence"

	caseUpper = "upper"
	caseLower = "lower"
	caseTitle = "title"
)

type groupingSeparator struct {
	position  int
	character string
}

type integerFormat struct {
	primary            string
	tcase              string
	ordinal            bool
	zeroCode           rune
	mandatoryDigits    int
	optionalDigits     int
	regular            bool
	groupingSeparators []groupingSeparator // when regular, the one repeating separator
	token              string
	parseWidth         int
}

var decimalGroups = []rune{
	0x30, 0x0660, 0x06F0, 0x07C0, 0x0966, 0x09E6, 0x0A66, 0x0AE6, 0x0B66, 0x0BE6, 0x0C66, 0x0CE6,
	0x0D66, 0x0DE6, 0x0E50, 0x0ED0, 0x0F20, 0x1040, 0x1090, 0x17E0, 0x1810, 0x1946, 0x19D0, 0x1A80,
	0x1A90, 0x1B50, 0x1BB0, 0x1C40, 0x1C50, 0xA620, 0xA8D0, 0xA900, 0xA9D0, 0xA9F0, 0xAA50, 0xABF0,
	0xFF10,
}

// jsSubstr is String.prototype.substr on runes.
func jsSubstr(s []rune, start, length int) string {
	if start < 0 {
		start = max(len(s)+start, 0)
	}
	start = min(start, len(s))
	end := min(start+max(length, 0), len(s))
	return string(s[start:end])
}

func formatIntegerValue(st *evalState, value float64, format *integerFormat) (string, error) {
	var out string
	negative := value < 0
	value = math.Abs(value)
	// datetime.js turns an infinite value into words, letters or roman
	// numerals by a loop or recursion that never ends; here it fails.
	if math.IsInf(value, 0) && format.primary != fmtDecimal {
		return "", &Error{Code: "D1001", Value: value}
	}
	switch format.primary {
	case fmtLetters:
		a := 'a'
		if format.tcase == caseUpper {
			a = 'A'
		}
		out = decimalToLetters(value, a)
	case fmtRoman:
		if value > maxRoman {
			out = decimalDigitsToString(decimalDigits(value), 0)
		} else {
			out = decimalToRoman(value)
			if format.tcase == caseUpper {
				out = strings.ToUpper(out)
			}
		}
	case fmtWords:
		out = numberToWords(value, format.ordinal)
		switch format.tcase {
		case caseUpper:
			out = strings.ToUpper(out)
		case caseLower:
			out = strings.ToLower(out)
		default:
		}
	case fmtDecimal:
		// The digits and separators a picture asks for are each at most
		// its length, and the grouping below takes time quadratic in them.
		if len(format.groupingSeparators) > 0 &&
			(format.mandatoryDigits > maxPictureLength || len(format.groupingSeparators) > maxPictureLength) {
			return "", pictureTooLong()
		}
		out = decimalDigitsToString(decimalDigits(value), 0)
		if pad := format.mandatoryDigits - len(out); pad > 0 {
			err := st.checkString(pad + len(out))
			if err != nil {
				return "", err
			}
			out = strings.Repeat("0", pad) + out
		}
		// Each step below copies out, through its runes, so each is
		// checked against MaxLength and ticks for the copy before it does.
		convert := func() error {
			err := st.checkString(len(out))
			if err == nil {
				err = st.work(1 + len(out)>>12)
			}
			return err
		}
		if format.zeroCode != '0' {
			err := convert()
			if err != nil {
				return "", err
			}
			runes := []rune(out)
			for i, r := range runes {
				runes[i] = r + format.zeroCode - '0'
			}
			out = string(runes)
		}
		if format.regular {
			sep := format.groupingSeparators[0]
			runes := []rune(out)
			n := (len(runes) - 1) / sep.position
			for ii := n; ii > 0; ii-- {
				err := convert()
				if err != nil {
					return "", err
				}
				runes = []rune(out)
				pos := len(runes) - ii*sep.position
				out = jsSubstr(runes, 0, pos) + sep.character + jsSubstr(runes, pos, len(runes))
			}
		} else {
			for _, sep := range slices.Backward(format.groupingSeparators) {
				err := convert()
				if err != nil {
					return "", err
				}
				runes := []rune(out)
				pos := len(runes) - sep.position
				out = jsSubstr(runes, 0, pos) + sep.character + jsSubstr(runes, pos, len(runes))
			}
		}
		if format.ordinal {
			err := convert()
			if err != nil {
				return "", err
			}
			runes := []rune(out)
			suffix := ""
			switch runes[len(runes)-1] {
			case '1':
				suffix = "st"
			case '2':
				suffix = "nd"
			case '3':
				suffix = "rd"
			default:
			}
			if suffix == "" || len(runes) > 1 && runes[len(runes)-2] == '1' {
				suffix = "th"
			}
			out += suffix
		}
	case fmtSequence:
		return "", &Error{Code: "D3130", Value: format.token}
	default:
	}
	if negative {
		out = "-" + out
	}
	return out, nil
}

// maxPictureLength bounds a picture that formats a number. Formatting
// inserts one grouping separator at a time into the string, as datetime.js
// and functions.js do, and $formatNumber's analysis rescans the picture for
// each separator, so both take time quadratic in the picture; real pictures
// are a few dozen characters. Parsing ($parseInteger, $toMillis) is not
// bounded: it groups nothing.
const maxPictureLength = 4096

// pictureTooLong is D3143, gostack's own error for a picture past
// maxPictureLength.
func pictureTooLong() error {
	return &Error{Code: "D3143", Value: float64(maxPictureLength)}
}

func analyseIntegerPicture(st *evalState, picture string) (*integerFormat, error) {
	format := &integerFormat{primary: fmtDecimal, tcase: caseLower}
	primaryFormat := picture
	if before, after, ok := strings.CutLast(picture, ";"); ok {
		primaryFormat = before
		if strings.HasPrefix(after, "o") {
			format.ordinal = true
		}
	}
	switch primaryFormat {
	case "A":
		format.tcase = caseUpper
		format.primary = fmtLetters
	case "a":
		format.primary = fmtLetters
	case "I":
		format.tcase = caseUpper
		format.primary = fmtRoman
	case "i":
		format.primary = fmtRoman
	case "W":
		format.tcase = caseUpper
		format.primary = fmtWords
	case "Ww":
		format.tcase = caseTitle
		format.primary = fmtWords
	case "w":
		format.primary = fmtWords
	default:
		zeroCode := rune(-1)
		mandatory, optional, position := 0, 0, 0
		var separators []groupingSeparator
		err := st.work(len(primaryFormat))
		if err != nil {
			return nil, err
		}
		codepoints := []rune(primaryFormat)
		slices.Reverse(codepoints)
		for _, cp := range codepoints {
			digit := false
			for _, group := range decimalGroups {
				if cp >= group && cp <= group+9 {
					digit = true
					mandatory++
					position++
					if zeroCode == -1 {
						zeroCode = group
					} else if group != zeroCode {
						return nil, &Error{Code: "D3131"}
					}
					break
				}
			}
			if !digit {
				if cp == '#' {
					position++
					optional++
				} else {
					// The separators are a list as long as the picture
					// makes them, held to MaxLength as any array is.
					err = st.checkArray(len(separators) + 1)
					if err != nil {
						return nil, err
					}
					separators = append(separators, groupingSeparator{position, string(cp)})
				}
			}
		}
		if mandatory == 0 {
			format.primary = fmtSequence
			format.token = primaryFormat
			break
		}
		format.zeroCode = zeroCode
		format.mandatoryDigits = mandatory
		format.optionalDigits = optional
		if regular := regularRepeat(separators); regular > 0 {
			format.regular = true
			format.groupingSeparators = []groupingSeparator{{regular, separators[0].character}}
		} else {
			format.groupingSeparators = separators
		}
	}
	return format, nil
}

func regularRepeat(separators []groupingSeparator) int {
	if len(separators) == 0 {
		return 0
	}
	for _, s := range separators[1:] {
		if s.character != separators[0].character {
			return 0
		}
	}
	factor := separators[0].position
	for _, s := range separators[1:] {
		factor = gcd(factor, s.position)
	}
	positions := make(map[int]bool, len(separators))
	for _, s := range separators {
		positions[s.position] = true
	}
	for index := 1; index <= len(separators); index++ {
		if !positions[index*factor] {
			return 0
		}
	}
	return factor
}

func fnFormatInteger(c *callCtx, args []any) (any, error) {
	value, ok := numArg(args, 0)
	if !ok {
		return nil, nil
	}
	st := c.env.state
	picture, _ := strArg(args, 1)
	format, err := analyseIntegerPicture(st, picture)
	if err != nil {
		return nil, err
	}
	return formatIntegerValue(st, math.Floor(value), format)
}

// optInt is a width modifier: undefined, or a number that may be NaN.
type optInt struct {
	set bool
	v   float64
}

type widthModifier struct{ min, max optInt }

type datePart struct {
	literal       bool
	value         string
	component     rune
	width         *widthModifier
	presentation1 string
	presentation2 string
	hasPres1      bool
	ordinal       bool
	names         string
	integerFormat *integerFormat
	n             float64
}

var defaultPresentationModifiers = map[rune]string{
	'Y': "1", 'M': "1", 'D': "1", 'd': "1", 'F': "n", 'W': "1", 'w': "1", 'X': "1", 'x': "1", 'H': "1", 'h': "1",
	'P': "n", 'm': "01", 's': "01", 'f': "1", 'Z': "01:01", 'z': "01:01", 'C': "n", 'E': "n",
}

const (
	maxWidthModifier = 100
	maxMatchSize     = 1e6
)

type fractionalFormat struct {
	picture   []rune
	format    *integerFormat
	minDigits float64
	maxDigits float64
}

func fractionalSecondsFormat(st *evalState, part *datePart) (*fractionalFormat, error) {
	picture := []rune(part.presentation1)
	format, err := analyseIntegerPicture(st, part.presentation1+";")
	if err != nil {
		return nil, err
	}
	minDigits := float64(format.mandatoryDigits)
	maxDigits := minDigits + float64(format.optionalDigits)
	if part.width != nil {
		if part.width.min.set {
			minDigits = jsMax(minDigits, part.width.min.v)
		}
		maxDigits = jsMax(maxDigits, minDigits)
		if part.width.max.set {
			maxDigits = jsMax(maxDigits, part.width.max.v)
		}
	} else if len(picture) == 1 {
		maxDigits = 3
	}
	return &fractionalFormat{picture, format, minDigits, maxDigits}, nil
}

// jsMax is Math.max of two numbers, where NaN wins.
func jsMax(a, b float64) float64 {
	if math.IsNaN(a) || math.IsNaN(b) {
		return math.NaN()
	}
	return math.Max(a, b)
}

// analyseDateTimePicture returns nil when maxLength is set and the picture
// cannot match a timestamp that long.
func analyseDateTimePicture(st *evalState, picture string, maxLength int) ([]*datePart, error) {
	var spec []*datePart
	minLength := 0
	err := st.work(len(picture) >> 12)
	if err != nil {
		return nil, err
	}
	pic := []rune(picture)
	// part checks the spec, one part longer, against MaxLength.
	part := func() {
		must(checkDateParts(st, len(spec)+1))
	}
	addLiteral := func(start, end int) {
		if end > start {
			part()
			literal := strings.ReplaceAll(string(pic[start:end]), "]]", "]")
			spec = append(spec, &datePart{literal: true, value: literal})
			minLength += len([]rune(literal))
		}
	}
	start, pos := 0, 0
	for pos < len(pic) {
		err = st.tick()
		if err != nil {
			return nil, err
		}
		if pic[pos] == '[' {
			if pos+1 < len(pic) && pic[pos+1] == '[' {
				addLiteral(start, pos)
				part()
				spec = append(spec, &datePart{literal: true, value: "["})
				minLength++
				pos += 2
				start = pos
				continue
			}
			addLiteral(start, pos)
			start = pos
			pos = -1
			for i := start; i < len(pic); i++ {
				if pic[i] == ']' {
					pos = i
					break
				}
			}
			if pos == -1 {
				return nil, &Error{Code: "D3135"}
			}
			err = st.work(pos - start)
			if err != nil {
				return nil, err
			}
			part()
			marker := []rune(strings.Join(strings.FieldsFunc(string(pic[start+1:pos]), isJSSpace), ""))
			def := &datePart{n: -1}
			if len(marker) > 0 {
				def.component = marker[0]
			}
			var presMod []rune
			if comma := lastRuneIndex(marker, ','); comma != -1 {
				widthMod := marker[comma+1:]
				var minW, maxW []rune
				hasMax := false
				if dash := slices.Index(widthMod, '-'); dash == -1 {
					minW = widthMod
				} else {
					minW = widthMod[:dash]
					maxW = widthMod[dash+1:]
					hasMax = true
				}
				w := &widthModifier{}
				var err error
				w.min, err = parseWidth(string(minW), true)
				if err != nil {
					return nil, err
				}
				w.max, err = parseWidth(string(maxW), hasMax)
				if err != nil {
					return nil, err
				}
				def.width = w
				presMod = marker[min(1, comma):max(1, comma)] // substring swaps reversed bounds
			} else if len(marker) > 0 {
				presMod = marker[1:]
			}
			switch {
			case len(presMod) == 1:
				def.presentation1, def.hasPres1 = string(presMod), true
			case len(presMod) > 1:
				last := presMod[len(presMod)-1]
				if strings.ContainsRune("atco", last) {
					def.presentation2 = string(last)
					if last == 'o' {
						def.ordinal = true
					}
					def.presentation1, def.hasPres1 = string(presMod[:len(presMod)-1]), true
				} else {
					def.presentation1, def.hasPres1 = string(presMod), true
				}
			default:
				def.presentation1, def.hasPres1 = defaultPresentationModifiers[def.component]
			}
			if !def.hasPres1 {
				return nil, &Error{Code: "D3132", Value: string(def.component)}
			}
			p1 := []rune(def.presentation1)
			switch {
			case len(p1) > 0 && p1[0] == 'n':
				def.names = caseLower
			case len(p1) > 0 && p1[0] == 'N':
				if len(p1) > 1 && p1[1] == 'n' {
					def.names = caseTitle
				} else {
					def.names = caseUpper
				}
			case def.component != 0 && strings.ContainsRune("YMDdFWwXxHhmsf", def.component):
				pattern := def.presentation1
				if def.presentation2 != "" {
					pattern += ";" + def.presentation2
				}
				format, err := analyseIntegerPicture(st, pattern)
				if err != nil {
					return nil, err
				}
				def.integerFormat = format
				if def.width != nil && def.width.min.set && float64(format.mandatoryDigits) < def.width.min.v {
					format.mandatoryDigits = int(def.width.min.v)
				}
				if def.component == 'Y' {
					def.n = -1
					if def.width != nil && def.width.max.set {
						def.n = def.width.max.v
						format.mandatoryDigits = int(def.n)
					} else if w := format.mandatoryDigits + format.optionalDigits; w >= 2 {
						def.n = float64(w)
					}
				}
				if len(spec) > 0 {
					prev := spec[len(spec)-1]
					if prev.integerFormat != nil && (format.primary == fmtDecimal || def.component == 'f') {
						prev.integerFormat.parseWidth = prev.integerFormat.mandatoryDigits
					}
				}
			default:
			}
			if def.component == 'Z' || def.component == 'z' {
				format, err := analyseIntegerPicture(st, def.presentation1)
				if err != nil {
					return nil, err
				}
				def.integerFormat = format
			}
			spec = append(spec, def)
			minLength++
			start = pos + 1
		}
		pos++
	}
	addLiteral(start, pos)
	if maxLength >= 0 && (minLength > maxLength || float64(len(spec))*float64(maxLength+1) > maxMatchSize) {
		return nil, nil
	}
	return spec, nil
}

// datePartWeight is how many values one part of a date picture counts
// against MaxLength. A part holds a datePart, its integer format and its
// strings, a few hundred bytes, where an array item is one word: counting
// each part as 16 items keeps a spec within MaxLength/16 parts, 1Mi at the
// default. The first freeDateParts parts count nothing, so that an ordinary
// picture fits any MaxLength, as it did before parts were counted.
const (
	datePartWeight = 16
	freeDateParts  = 4096
)

// checkDateParts fails D2015 when a date picture of n parts would pass
// MaxLength, each part past freeDateParts counting datePartWeight values.
func checkDateParts(st *evalState, n int) error {
	n -= freeDateParts
	if n <= 0 {
		return nil
	}
	if n > math.MaxInt/datePartWeight {
		return st.checkArray(math.MaxInt)
	}
	return st.checkArray(n * datePartWeight)
}

func isJSSpace(r rune) bool { return unicode.IsSpace(r) || r == 0xFEFF }

func lastRuneIndex(s []rune, r rune) int {
	for i, v := range slices.Backward(s) {
		if v == r {
			return i
		}
	}
	return -1
}

func parseWidth(wm string, present bool) (optInt, error) {
	if !present || wm == "*" {
		return optInt{}, nil
	}
	width := jsParseInt(wm)
	if width > maxWidthModifier {
		return optInt{}, &Error{Code: "D3142", Value: wm}
	}
	return optInt{set: true, v: width}, nil
}

// jsParseInt is parseInt(s) with no radix.
func jsParseInt(s string) float64 {
	s = strings.TrimLeftFunc(s, isJSSpace)
	sign := 1.0
	if s != "" && (s[0] == '+' || s[0] == '-') {
		if s[0] == '-' {
			sign = -1
		}
		s = s[1:]
	}
	base := 10
	if len(s) >= 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		base = 16
		s = s[2:]
	}
	end := 0
	for end < len(s) && digitValue(s[end]) < base {
		end++
	}
	if end == 0 {
		return math.NaN()
	}
	if base == 10 {
		f, _ := strconv.ParseFloat(s[:end], 64)
		return sign * f
	}
	v := 0.0
	for i := range end {
		v = v*16 + float64(digitValue(s[i]))
	}
	return sign * v
}

func digitValue(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'Z':
		return int(c-'A') + 10
	}
	return 99
}

var (
	dayNames   = []string{"", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}
	monthNames = []string{
		"January", "February", "March", "April", "May", "June", "July", "August", "September",
		"October", "November", "December",
	}
)

const millisInADay = 1000 * 60 * 60 * 24

// jsDateUTC is Date.UTC: years 0 to 99 mean 1900 to 1999, and fields
// overflow into the next larger one.
func jsDateUTC(y, mo, d, h, mi, s, ms float64) float64 {
	for _, v := range []float64{y, mo, d, h, mi, s, ms} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return math.NaN()
		}
	}
	y = math.Trunc(y)
	if y >= 0 && y <= 99 {
		y += 1900
	}
	mo, d, h, mi, s, ms = math.Trunc(mo), math.Trunc(d), math.Trunc(h), math.Trunc(mi), math.Trunc(s), math.Trunc(ms)
	ym := y + math.Floor(mo/12)
	mn := math.Mod(mo, 12)
	if mn < 0 {
		mn += 12
	}
	if math.Abs(ym) > 400000 {
		return math.NaN()
	}
	first := time.Date(int(ym), time.Month(mn+1), 1, 0, 0, 0, 0, time.UTC)
	day := float64(first.Unix()/86400) + d - 1
	t := day*millisInADay + h*3600000 + mi*60000 + s*1000 + ms
	if math.Abs(t) > 8.64e15 {
		return math.NaN()
	}
	return t + 0
}

// jsDate is a Date's UTC fields; invalid holds for an invalid Date.
type jsDate struct {
	millis  float64
	invalid bool
	t       time.Time
}

func newJSDate(millis float64) jsDate {
	if math.IsNaN(millis) || math.Abs(millis) > 8.64e15 {
		return jsDate{millis: math.NaN(), invalid: true}
	}
	millis = math.Trunc(millis) + 0
	return jsDate{millis: millis, t: time.UnixMilli(int64(millis)).UTC()}
}

func (d jsDate) field(f func(time.Time) int) float64 {
	if d.invalid {
		return math.NaN()
	}
	return float64(f(d.t))
}

func (d jsDate) year() float64  { return d.field(time.Time.Year) }
func (d jsDate) month() float64 { return d.field(func(t time.Time) int { return int(t.Month()) - 1 }) }
func (d jsDate) date() float64  { return d.field(time.Time.Day) }
func (d jsDate) day() float64   { return d.field(func(t time.Time) int { return int(t.Weekday()) }) }
func (d jsDate) hours() float64 { return d.field(time.Time.Hour) }
func (d jsDate) mins() float64  { return d.field(time.Time.Minute) }
func (d jsDate) secs() float64  { return d.field(time.Time.Second) }
func (d jsDate) ms() float64    { return d.field(func(t time.Time) int { return t.Nanosecond() / 1e6 }) }

func startOfFirstWeek(year, month float64) float64 {
	jan1 := jsDateUTC(year, month, 1, 0, 0, 0, 0)
	dayOfJan1 := newJSDate(jan1).day()
	if dayOfJan1 == 0 {
		dayOfJan1 = 7
	}
	if dayOfJan1 > 4 {
		return jan1 + (8-dayOfJan1)*millisInADay
	}
	return jan1 - (dayOfJan1-1)*millisInADay
}

func nextMonth(y, m float64) (float64, float64) {
	if m == 11 {
		return y + 1, 0
	}
	return y, m + 1
}

func previousMonth(y, m float64) (float64, float64) {
	if m == 0 {
		return y - 1, 11
	}
	return y, m - 1
}

func deltaWeeks(start, end float64) float64 { return (end-start)/(millisInADay*7) + 1 }

// dateTimeFragment is getDateTimeFragment: a number, a string, or nil.
func dateTimeFragment(date jsDate, component rune) any {
	switch component {
	case 'Y':
		return date.year()
	case 'M':
		return date.month() + 1
	case 'D':
		return date.date()
	case 'd':
		today := jsDateUTC(date.year(), date.month(), date.date(), 0, 0, 0, 0)
		firstJan := jsDateUTC(date.year(), 0, 1, 0, 0, 0, 0)
		return (today-firstJan)/millisInADay + 1
	case 'F':
		v := date.day()
		if v == 0 {
			v = 7
		}
		return v
	case 'W':
		y := date.year()
		startOfWeek1 := startOfFirstWeek(y, 0)
		today := jsDateUTC(y, date.month(), date.date(), 0, 0, 0, 0)
		week := deltaWeeks(startOfWeek1, today)
		if week > 52 {
			if today >= startOfFirstWeek(y+1, 0) {
				week = 1
			}
		} else if week < 1 {
			week = deltaWeeks(startOfFirstWeek(y-1, 0), today)
		}
		return math.Floor(week)
	case 'w':
		y, m := date.year(), date.month()
		startOfWeek1 := startOfFirstWeek(y, m)
		today := jsDateUTC(y, m, date.date(), 0, 0, 0, 0)
		week := deltaWeeks(startOfWeek1, today)
		if week > 4 {
			if today >= startOfFirstWeek(nextMonth(y, m)) {
				week = 1
			}
		} else if week < 1 {
			week = deltaWeeks(startOfFirstWeek(previousMonth(y, m)), today)
		}
		return math.Floor(week)
	case 'X':
		y := date.year()
		now := date.millis
		switch {
		case now < startOfFirstWeek(y, 0):
			return y - 1
		case now >= startOfFirstWeek(y+1, 0):
			return y + 1
		}
		return y
	case 'x':
		y, m := date.year(), date.month()
		now := date.millis
		ny, nm := nextMonth(y, m)
		switch {
		case now < startOfFirstWeek(y, m):
			_, pm := previousMonth(y, m)
			return pm + 1
		case now >= startOfFirstWeek(ny, nm):
			return nm + 1
		}
		return m + 1
	case 'H':
		return date.hours()
	case 'h':
		v := math.Mod(date.hours(), 12)
		if v == 0 {
			v = 12
		}
		return v
	case 'P':
		if date.invalid {
			return "am"
		}
		if date.hours() >= 12 {
			return "pm"
		}
		return "am"
	case 'm':
		return date.mins()
	case 's':
		return date.secs()
	case 'f':
		return date.ms()
	case 'C', 'E':
		return "ISO"
	}
	return nil
}

var iso8601Picture = "[Y0001]-[M01]-[D01]T[H01]:[m01]:[s01].[f001][Z01:01t]"

func formatDateTime(st *evalState, millis float64, picture *string, timezone *string) (string, error) {
	offsetHours, offsetMinutes := 0.0, 0.0
	if timezone != nil {
		offset := jsParseInt(*timezone)
		offsetMinutes = math.Mod(offset, 100)
		offsetHours = (offset - offsetMinutes) / 100
	}
	pic := iso8601Picture
	if picture != nil {
		pic = *picture
	}
	spec, err := analyseDateTimePicture(st, pic, -1)
	if err != nil {
		return "", err
	}
	offsetMillis := (60*offsetHours + offsetMinutes) * 60 * 1000
	date := newJSDate(millis + offsetMillis)
	var b strings.Builder
	write := func(s string) error {
		werr := st.checkString(b.Len() + len(s))
		if werr == nil {
			werr = st.work(len(s) >> 12)
		}
		if werr != nil {
			return werr
		}
		b.WriteString(s)
		return nil
	}
	for _, part := range spec {
		err = st.tick()
		if err != nil {
			return "", err
		}
		if part.literal {
			err = write(part.value)
			if err != nil {
				return "", err
			}
			continue
		}
		s, err := formatComponent(st, date, part, offsetHours, offsetMinutes)
		if err == nil {
			err = write(s)
		}
		if err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

func formatComponent(st *evalState, date jsDate, part *datePart, offsetHours, offsetMinutes float64) (string, error) {
	value := dateTimeFragment(date, part.component)
	switch {
	case strings.ContainsRune("YMDdFWwXxHhms", part.component) && part.component != 0:
		num, _ := value.(float64)
		if part.component == 'Y' && part.n != -1 {
			num = math.Mod(num, math.Pow(10, part.n))
		}
		if part.names != "" {
			var name string
			switch part.component {
			case 'M', 'x':
				if i := int(num) - 1; !math.IsNaN(num) && i >= 0 && i < len(monthNames) && float64(i) == num-1 {
					name = monthNames[i]
				}
			case 'F':
				if i := int(num); !math.IsNaN(num) && i >= 0 && i < len(dayNames) {
					name = dayNames[i]
				}
			default:
				return "", &Error{Code: "D3133", Value: string(part.component)}
			}
			switch part.names {
			case caseUpper:
				name = strings.ToUpper(name)
			case caseLower:
				name = strings.ToLower(name)
			default:
			}
			if part.width != nil && part.width.max.set && float64(len([]rune(name))) > part.width.max.v {
				// substring(0, max) in datetime.js: a negative width,
				// which "[MNn,1--3]" parses to, keeps nothing.
				name = string([]rune(name)[:max(int(part.width.max.v), 0)])
			}
			return name, nil
		}
		return formatIntegerValue(st, num, part.integerFormat)
	case part.component == 'f':
		if part.names != "" {
			return "", &Error{Code: "D3133", Value: string(part.component)}
		}
		num, _ := value.(float64)
		if part.integerFormat.primary != fmtDecimal || math.IsNaN(num) {
			return formatIntegerValue(st, num, part.integerFormat)
		}
		ff, err := fractionalSecondsFormat(st, part)
		if err != nil {
			return "", err
		}
		padded := "00" + strconv.Itoa(int(num))
		fraction := strings.TrimRight(padded[len(padded)-3:], "0")
		if float64(len(fraction)) < ff.minDigits {
			fraction += strings.Repeat("0", int(ff.minDigits)-len(fraction))
		}
		if maxD := ff.maxDigits; !math.IsNaN(maxD) && float64(len(fraction)) > maxD {
			fraction = fraction[:max(int(maxD), 0)]
		}
		digits := make([]string, len(fraction))
		for i := range fraction {
			digits[i] = string(ff.format.zeroCode + rune(fraction[i]-'0'))
		}
		// Each separator in the picture is prepended to its digit, a copy
		// of all that digit holds so far.
		position := 0
		for _, ch := range ff.picture {
			err = st.tick()
			if err != nil {
				return "", err
			}
			if ch == '#' || ch >= ff.format.zeroCode && ch <= ff.format.zeroCode+9 {
				position++
			} else if position < len(digits) {
				// Each separator copies the digit it joins, so a picture of
				// many separators takes time quadratic in them: the copy
				// ticks in proportion to its length.
				n := len(digits[position]) + utf8.RuneLen(ch)
				err = st.checkString(n)
				if err == nil {
					err = st.work(n >> 12)
				}
				if err != nil {
					return "", err
				}
				digits[position] = string(ch) + digits[position]
			}
		}
		return strings.Join(digits, ""), nil
	case part.component == 'Z' || part.component == 'z':
		offset := offsetHours*100 + offsetMinutes
		var s string
		var err error
		if part.integerFormat.regular {
			s, err = formatIntegerValue(st, math.Abs(offset), part.integerFormat)
		} else {
			switch numDigits := part.integerFormat.mandatoryDigits; numDigits {
			case 1, 2:
				s, err = formatIntegerValue(st, math.Abs(offsetHours), part.integerFormat)
				if err == nil && offsetMinutes != 0 {
					twoDigits := &integerFormat{primary: fmtDecimal, zeroCode: '0', mandatoryDigits: 2}
					m, _ := formatIntegerValue(st, math.Abs(offsetMinutes), twoDigits)
					s += ":" + m
				}
			case 3, 4:
				s, err = formatIntegerValue(st, math.Abs(offset), part.integerFormat)
			default:
				return "", &Error{Code: "D3134", Value: float64(numDigits)}
			}
		}
		if err != nil {
			return "", err
		}
		if offset < 0 {
			s = "-" + s
		} else {
			s = "+" + s
		}
		if part.component == 'z' {
			s = "GMT" + s
		}
		if offset == 0 && part.presentation2 == "t" {
			s = "Z"
		}
		return s, nil
	case part.component == 'P':
		s, _ := value.(string)
		if part.names == caseUpper {
			s = strings.ToUpper(s)
		}
		return s, nil
	}
	if value == nil {
		return "undefined", nil
	}
	return rawString(value), nil
}

// The parsing side of datetime.js: a matcher per picture part, then a
// search for a way to split the timestamp across them.

const (
	digitChars     = "0123456789"
	letterChars    = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	romanChars     = "MDCLXVI"
	wordSeparators = "-, "
)

var ordinalSuffixes = []string{"TH", "ST", "ND", "RD"}

type matcher struct {
	literal   []rune
	isLiteral bool
	starts    []bool // where literal occurs in the timestamp, computed on first use
	component rune
	prefix    []string
	chars     string
	separator string
	minutes   bool
	width     int
	ordinal   bool
	words     bool
	parse     func(*evalState, string) any
	hasParse  bool
	isInteger bool
}

func generateIntegerMatcher(format *integerFormat) (*matcher, error) {
	m := &matcher{isInteger: true, hasParse: true}
	isUpper := format.tcase == caseUpper
	switch format.primary {
	case fmtLetters:
		m.chars = letterChars
		a := 'a'
		if isUpper {
			a = 'A'
		}
		m.parse = func(_ *evalState, v string) any { return lettersToDecimal(v, a) }
	case fmtRoman:
		m.chars = romanChars
		m.parse = func(_ *evalState, v string) any {
			if !isUpper {
				v = strings.ToUpper(v)
			}
			return romanToDecimal(v)
		}
	case fmtWords:
		m.words = true
		m.parse = func(st *evalState, v string) any { return wordsToNumber(st, strings.ToLower(v)) }
	case fmtDecimal:
		m.chars = digitChars
		m.width = format.parseWidth
		m.ordinal = format.ordinal
		m.parse = func(_ *evalState, v string) any {
			digits := []rune(v)
			if format.ordinal {
				digits = digits[:max(len(digits)-2, 0)]
			}
			s := removeGroupingSeparators(string(digits), format)
			if format.zeroCode != '0' {
				s = toASCIIDigits(s, format.zeroCode)
			}
			return jsParseInt(s)
		}
	case fmtSequence:
		return nil, &Error{Code: "D3130", Value: format.token}
	default:
	}
	return m, nil
}

func toASCIIDigits(digits string, zeroCode rune) string {
	runes := []rune(digits)
	for i, r := range runes {
		if r >= zeroCode && r <= zeroCode+9 {
			runes[i] = r - zeroCode + '0'
		}
	}
	return string(runes)
}

func removeGroupingSeparators(digits string, format *integerFormat) string {
	if len(format.groupingSeparators) == 0 {
		return digits
	}
	characters := map[string]bool{}
	for _, s := range format.groupingSeparators {
		characters[s.character] = true
	}
	return strings.Map(func(r rune) rune {
		if characters[string(r)] {
			return -1
		}
		return r
	}, digits)
}

func generateDateMatchers(st *evalState, spec []*datePart) ([]*matcher, error) {
	out := make([]*matcher, len(spec))
	for i, part := range spec {
		err := st.work(1 + len(part.value)>>12)
		if err != nil {
			return nil, err
		}
		var res *matcher
		switch {
		case part.literal:
			res = &matcher{isLiteral: true, literal: []rune(canonicalize(part.value))}
		case part.component == 'Z' || part.component == 'z':
			res = &matcher{hasParse: true, chars: digitChars}
			var separator *groupingSeparator
			if part.integerFormat.regular {
				separator = &part.integerFormat.groupingSeparators[0]
			}
			if part.component == 'z' {
				res.prefix = []string{"G", "M", "T", "-+"}
			} else {
				res.prefix = []string{"-+"}
			}
			if separator != nil {
				res.separator = canonicalize(separator.character)
			} else if part.integerFormat.mandatoryDigits <= 2 {
				res.minutes = true
			}
			if part.integerFormat.parseWidth != 0 {
				if separator != nil {
					res.width = separator.position
				} else if md := part.integerFormat.mandatoryDigits; md == 2 || md == 4 {
					res.width = md
				}
			}
			component := part.component
			res.parse = func(_ *evalState, value string) any {
				v := []rune(value)
				if component == 'z' {
					v = v[min(3, len(v)):]
				}
				sign := 1.0
				if len(v) > 0 && v[0] == '-' {
					sign = -1
				}
				if len(v) > 0 {
					v = v[1:]
				}
				var hours, minutes float64
				switch {
				case separator != nil:
					position := runeIndex(canonicalize(string(v)), canonicalize(separator.character))
					hours = jsParseInt(runeSub(string(v), 0, position))
					minutes = jsParseInt(string(v[min(max(position+len([]rune(separator.character)), 0), len(v)):]))
				case slices.Contains(v, ':'):
					colon := slices.Index(v, ':')
					hours = jsParseInt(string(v[:colon]))
					minutes = jsParseInt(string(v[colon+1:]))
				default:
					if len(v) <= 2 {
						hours = jsParseInt(string(v))
					} else {
						hours = jsParseInt(string(v[:len(v)-2]))
						minutes = jsParseInt(string(v[len(v)-2:]))
					}
				}
				return sign * (hours*60 + minutes)
			}
		case part.component == 'f':
			res = &matcher{hasParse: true, chars: digitChars}
			if part.integerFormat != nil && part.integerFormat.parseWidth != 0 && part.integerFormat.primary == fmtDecimal {
				ff, err := fractionalSecondsFormat(st, part)
				if err != nil {
					return nil, err
				}
				if ff.minDigits == ff.maxDigits {
					res.width = int(ff.minDigits)
				}
			}
			res.parse = func(_ *evalState, value string) any {
				return parseJSFloat("0."+runeSub(value, 0, 3)) * 1000
			}
		case part.integerFormat != nil:
			m, err := generateIntegerMatcher(part.integerFormat)
			if err != nil {
				return nil, err
			}
			res = m
		default:
			res = &matcher{hasParse: true, chars: letterChars}
			lookup := map[string]float64{}
			truncate := func(name string) string {
				if part.width != nil && part.width.max.set && part.width.max.v != 0 && !math.IsNaN(part.width.max.v) {
					r := []rune(name)
					return string(r[:min(len(r), max(int(part.width.max.v), 0))])
				}
				return name
			}
			switch part.component {
			case 'M', 'x':
				for i, name := range monthNames {
					lookup[truncate(name)] = float64(i + 1)
				}
			case 'F':
				for i, name := range dayNames {
					if i > 0 {
						lookup[truncate(name)] = float64(i)
					}
				}
			case 'P':
				lookup["am"], lookup["AM"] = 0, 0
				lookup["pm"], lookup["PM"] = 1, 1
			default:
				return nil, &Error{Code: "D3133", Value: string(part.component)}
			}
			res.parse = func(_ *evalState, value string) any {
				if v, ok := lookup[value]; ok {
					return v
				}
				return nil
			}
		}
		res.component = part.component
		out[i] = res
	}
	return out, nil
}

// canonicalize upper-cases a string without changing its length or
// turning a non-ASCII letter into an ASCII one.
func canonicalize(s string) string {
	runes := []rune(s)
	for i, r := range runes {
		if r < 128 {
			runes[i] = unicode.ToUpper(r)
			continue
		}
		u := unicode.ToUpper(r)
		if u >= 128 && (u <= 0xFFFF || r > 0xFFFF) {
			runes[i] = u
		}
	}
	return string(runes)
}

const (
	matchFailed  = 1
	matchVisited = 2
)

type cursor interface {
	start(pos int)
	next() int
}

type matchContext struct {
	text        []rune
	length      int
	stride      int
	memo        []uint8
	runEnds     map[string][]int
	lowestTried []int
}

func (mc *matchContext) literalAt(part *matcher, pos int) bool {
	literal := part.literal
	starts := part.starts
	if starts == nil {
		overlap := make([]int, len(literal))
		for ii, kk := 1, 0; ii < len(literal); ii++ {
			for kk > 0 && literal[ii] != literal[kk] {
				kk = overlap[kk-1]
			}
			if literal[ii] == literal[kk] {
				kk++
			}
			overlap[ii] = kk
		}
		starts = make([]bool, mc.stride)
		if len(literal) > 0 {
			for ii, kk := 0, 0; ii < mc.length; ii++ {
				for kk > 0 && mc.text[ii] != literal[kk] {
					kk = overlap[kk-1]
				}
				if mc.text[ii] == literal[kk] {
					kk++
				}
				if kk == len(literal) {
					starts[ii-kk+1] = true
					kk = overlap[kk-1]
				}
			}
		} else {
			for i := range starts {
				starts[i] = true
			}
		}
		part.starts = starts
	}
	return pos < len(starts) && starts[pos]
}

func (mc *matchContext) runEnd(chars string, pos int) int {
	ends, ok := mc.runEnds[chars]
	if !ok {
		ends = make([]int, mc.stride)
		ends[mc.length] = mc.length
		for ii := mc.length - 1; ii >= 0; ii-- {
			if strings.ContainsRune(chars, mc.text[ii]) {
				ends[ii] = ends[ii+1]
			} else {
				ends[ii] = ii
			}
		}
		mc.runEnds[chars] = ends
	}
	if pos > mc.length {
		return pos
	}
	return ends[pos]
}

func (mc *matchContext) startsWith(s []rune, pos int) bool {
	if pos+len(s) > mc.length || pos < 0 {
		return false
	}
	return slices.Equal(mc.text[pos:pos+len(s)], s)
}

func (mc *matchContext) charAt(pos int) (rune, bool) {
	if pos < 0 || pos >= mc.length {
		return 0, false
	}
	return mc.text[pos], true
}

func (mc *matchContext) nextWords(pos int) []string {
	ch, ok := mc.charAt(pos)
	if !ok {
		return nil
	}
	if w := wordsByInitial[ch]; w != nil {
		return w
	}
	if strings.ContainsRune(wordSeparators, ch) {
		return []string{string(ch)}
	}
	return nil
}

type wordsCursor struct {
	mc        *matchContext
	base      int
	positions []int
	options   [][]string
	tried     []int
	depth     int
}

func (c *wordsCursor) push(pos int) {
	if c.depth == len(c.positions) {
		c.positions = append(c.positions, 0)
		c.options = append(c.options, nil)
		c.tried = append(c.tried, 0)
	}
	c.positions[c.depth] = pos
	c.options[c.depth] = c.mc.nextWords(pos)
	c.tried[c.depth] = 0
	c.depth++
}

func (c *wordsCursor) start(pos int) {
	c.depth = 0
	if c.mc.memo[c.base+pos]&matchVisited == 0 {
		c.push(pos)
	}
}

func (c *wordsCursor) next() int {
	for c.depth > 0 {
		top := c.depth - 1
		if c.tried[top] < len(c.options[top]) {
			word := c.options[top][c.tried[top]]
			c.tried[top]++
			wr := []rune(word)
			pos := c.positions[top] + len(wr)
			if c.mc.startsWith(wr, c.positions[top]) && c.mc.memo[c.base+pos]&matchVisited == 0 {
				c.mc.memo[c.base+pos] |= matchVisited
				c.push(pos)
			}
		} else {
			c.depth--
			if top > 0 {
				return c.positions[top]
			}
		}
	}
	return -1
}

type partCursor struct {
	mc        *matchContext
	part      *matcher
	base      int
	low, high int
	key       int
	first     int
}

func (c *partCursor) only(end int) { c.low, c.high = end, end }

func (c *partCursor) start(pos int) {
	mc, part := c.mc, c.part
	c.low, c.high, c.key, c.first = 0, -1, -1, -1
	if part.isLiteral {
		if mc.literalAt(part, pos) {
			c.only(pos + len(part.literal))
		}
		return
	}
	from := pos
	for _, p := range part.prefix {
		ch, ok := mc.charAt(from)
		if !ok || !strings.ContainsRune(p, ch) {
			return
		}
		from++
	}
	if part.separator != "" {
		head := mc.runEnd(part.chars, from)
		sep := []rune(part.separator)
		if head == from || !mc.startsWith(sep, head) {
			return
		}
		from = head + len(sep)
	}
	end := mc.runEnd(part.chars, from)
	if end == from {
		return
	}
	if part.width != 0 {
		if part.width <= 0 || from+part.width > end {
			return
		}
		end = from + part.width
	}
	if part.minutes {
		if ch, ok := mc.charAt(end); ok && ch == ':' && mc.runEnd(digitChars, end+1) >= end+3 {
			c.first = end + 3
		}
	}
	if part.width == 0 && !part.ordinal {
		c.key = c.base + end
		c.low = from + 1
		if lt := mc.lowestTried[c.key]; lt == 0 {
			c.high = end
		} else {
			c.high = min(end, lt-2)
		}
		return
	}
	if !part.ordinal {
		c.only(end)
	} else if end+2 <= mc.length && slices.Contains(ordinalSuffixes, string(mc.text[end:end+2])) {
		c.only(end + 2)
	}
}

func (c *partCursor) next() int {
	if c.first != -1 {
		end := c.first
		c.first = -1
		return end
	}
	if c.high < c.low {
		return -1
	}
	if c.key != -1 {
		c.mc.lowestTried[c.key] = c.high + 1
	}
	end := c.high
	c.high--
	return end
}

func matchParts(st *evalState, parts []*matcher, timestamp string) ([]string, error) {
	err := st.work(len(timestamp) >> 12)
	if err != nil {
		return nil, err
	}
	ts := []rune(timestamp)
	count := len(parts)
	stride := len(ts) + 1
	if count == 0 {
		if len(ts) == 0 {
			return []string{}, nil
		}
		return nil, nil
	}
	// The memo and the lowest ends tried, one entry for each part and
	// position, which analyseDateTimePicture bounds at maxMatchSize.
	err = st.work((stride * count) >> 12)
	if err != nil {
		return nil, err
	}
	mc := &matchContext{
		text:        []rune(canonicalize(timestamp)),
		length:      len(ts),
		stride:      stride,
		memo:        make([]uint8, stride*count),
		runEnds:     map[string][]int{},
		lowestTried: make([]int, stride*count),
	}
	cursors := make([]cursor, count)
	for i, part := range parts {
		if part.words {
			cursors[i] = &wordsCursor{mc: mc, base: i * stride}
		} else {
			cursors[i] = &partCursor{mc: mc, part: part, base: i * stride}
		}
	}
	starts := make([]int, count)
	ends := make([]int, count)
	depth := 0
	enter := func(index, pos int) {
		starts[index] = pos
		cursors[index].start(pos)
		depth = index + 1
	}
	enter(0, 0)
	for depth > 0 {
		err = st.tick()
		if err != nil {
			return nil, err
		}
		index := depth - 1
		end := cursors[index].next()
		switch {
		case end == -1:
			mc.memo[index*stride+starts[index]] |= matchFailed
			depth--
		case index == count-1:
			if end == mc.length {
				ends[index] = end
				out := make([]string, count)
				for ii := range count {
					out[ii] = string(ts[starts[ii]:ends[ii]])
				}
				return out, nil
			}
		case end < stride && mc.memo[(index+1)*stride+end]&matchFailed == 0:
			ends[index] = end
			enter(index+1, end)
		default:
		}
	}
	return nil, nil
}

func fnParseInteger(c *callCtx, args []any) (any, error) {
	value, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	st := c.env.state
	picture, _ := strArg(args, 1)
	format, err := analyseIntegerPicture(st, picture)
	if err != nil {
		return nil, err
	}
	m, err := generateIntegerMatcher(format)
	if err != nil {
		return nil, err
	}
	// Parsing makes a few linear passes over value, converting it to runes
	// or lower case on the way.
	err = st.work(len(value) >> 12)
	if err != nil {
		return nil, err
	}
	return m.parse(st, value), nil
}

// jsTruthyNumber is a component's truthiness in the date masks.
func componentSet(v any) bool {
	switch t := v.(type) {
	case float64:
		return t != 0 && !math.IsNaN(t)
	case string:
		return t != ""
	}
	return false
}

func parseDateTime(st *evalState, timestamp, picture string, now time.Time) (any, error) {
	spec, err := analyseDateTimePicture(st, picture, len([]rune(timestamp)))
	if err != nil || spec == nil {
		return nil, err
	}
	parts, err := generateDateMatchers(st, spec)
	if err != nil {
		return nil, err
	}
	info, err := matchParts(st, parts, timestamp)
	if err != nil || info == nil {
		return nil, err
	}
	const (
		dmA = 161
		dmB = 130
		dmC = 84
		dmD = 72
		tmA = 23
		tmB = 47
	)
	components := map[rune]any{}
	for i, s := range info {
		if parts[i].hasParse {
			components[parts[i].component] = parts[i].parse(st, s)
		}
	}
	if len(components) == 0 {
		return nil, nil
	}
	mask := 0
	shift := func(c rune) {
		mask <<= 1
		if componentSet(components[c]) {
			mask++
		}
	}
	isType := func(t int) bool { return ^t&mask == 0 && t&mask != 0 }
	for _, c := range "YXMxWwdD" {
		shift(c)
	}
	dateA := isType(dmA)
	dateB := !dateA && isType(dmB)
	dateC := isType(dmC)
	dateD := !dateC && isType(dmD)
	mask = 0
	for _, c := range "PHhmsf" {
		shift(c)
	}
	timeA := isType(tmA)
	timeB := !timeA && isType(tmB)
	dateComps := "YMD"
	switch {
	case dateB:
		dateComps = "YD"
	case dateC:
		dateComps = "XxwF"
	case dateD:
		dateComps = "XWF"
	default:
	}
	timeComps := "Hmsf"
	if timeB {
		timeComps = "Phmsf"
	}
	nowDate := newJSDate(float64(now.UnixMilli()))
	startSpecified, endSpecified := false, false
	for _, c := range dateComps + timeComps {
		if components[c] == nil {
			if startSpecified {
				if strings.ContainsRune("MDd", c) {
					components[c] = 1.0
				} else {
					components[c] = 0.0
				}
				endSpecified = true
			} else {
				components[c] = dateTimeFragment(nowDate, c)
			}
		} else {
			startSpecified = true
			if endSpecified {
				return nil, &Error{Code: "D3136"}
			}
		}
	}
	num := func(c rune) float64 {
		if f, ok := components[c].(float64); ok {
			return f
		}
		return math.NaN()
	}
	if m := num('M'); m > 0 {
		components['M'] = m - 1
	} else {
		components['M'] = 0.0
	}
	if dateB {
		firstJan := jsDateUTC(num('Y'), 0, 1, 0, 0, 0, 0)
		derived := newJSDate(firstJan + (num('d')-1)*millisInADay)
		components['M'] = derived.month()
		components['D'] = derived.date()
	}
	if dateC || dateD {
		return nil, &Error{Code: "D3136"}
	}
	if timeB {
		h := num('h')
		if h == 12 {
			h = 0
		}
		if p, ok := components['P'].(float64); ok && p == 1 {
			h += 12
		}
		components['H'] = h
	}
	millis := jsDateUTC(num('Y'), num('M'), num('D'), num('H'), num('m'), num('s'), num('f'))
	offset := components['Z']
	if !componentSet(offset) {
		offset = components['z']
	}
	if o, ok := offset.(float64); ok && componentSet(o) {
		millis -= o * 60 * 1000
	}
	return millis, nil
}

var iso8601 = regexp.MustCompile(`^(\d{4})(-[01]\d)?(-[0-3]\d)?` +
	`(T([0-2]\d):([0-5]\d):([0-5]\d))?(\.\d+)?([+-][0-2]\d:?[0-5]\d|Z)?$`)

// shortenFraction cuts a run of more than three digits after the first '.'
// in s to its first three. The fraction is the only part of iso8601 with
// no bound on its length and the milliseconds read only three digits of
// it, so s matches the pattern exactly when the result does, and parses to
// the same time. It ticks st for each 4 KiB of digits it reads; what is
// left for the pattern is bounded but for text it fails on at once.
func shortenFraction(st *evalState, s string) (string, error) {
	dot := strings.IndexByte(s, '.')
	if dot < 0 {
		return s, nil
	}
	end := dot + 1
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
		if (end-dot)&4095 == 0 {
			err := st.tick()
			if err != nil {
				return "", err
			}
		}
	}
	if end-dot-1 <= 3 {
		return s, nil
	}
	return s[:dot+4] + s[end:], nil
}

// parseISO8601 is Date.parse for the strings the iso8601 pattern accepts.
// A timestamp without an offset is read as UTC.
func parseISO8601(s string) float64 {
	m := iso8601.FindStringSubmatch(s)
	atoi := func(v string) float64 {
		f, _ := strconv.ParseFloat(v, 64)
		return f
	}
	year := atoi(m[1])
	month, day := 1.0, 1.0
	if m[2] != "" {
		month = atoi(m[2][1:])
	}
	if m[3] != "" {
		if m[2] == "" {
			return math.NaN()
		}
		day = atoi(m[3][1:])
	}
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return math.NaN()
	}
	h, mi, sec, ms := 0.0, 0.0, 0.0, 0.0
	if m[4] != "" {
		h, mi, sec = atoi(m[5]), atoi(m[6]), atoi(m[7])
		if h > 24 || (h == 24 && (mi > 0 || sec > 0)) {
			return math.NaN()
		}
	}
	if m[8] != "" {
		if m[4] == "" {
			return math.NaN()
		}
		frac := (m[8][1:] + "00")[:3]
		ms = atoi(frac)
	}
	t := time.Date(int(year), time.Month(month), int(day), 0, 0, 0, 0, time.UTC)
	if t.Day() != int(day) {
		return math.NaN()
	}
	millis := float64(t.UnixMilli()) + h*3600000 + mi*60000 + sec*1000 + ms
	if z := m[9]; z != "" && z != "Z" {
		sign := 1.0
		if z[0] == '-' {
			sign = -1
		}
		digits := strings.ReplaceAll(z[1:], ":", "")
		millis -= sign * (atoi(digits[:2])*60 + atoi(digits[2:])) * 60000
	}
	return millis
}

func fnToMillis(c *callCtx, args []any) (any, error) {
	timestamp, ok := strArg(args, 0)
	if !ok {
		return nil, nil
	}
	picture, hasPicture := strArg(args, 1)
	if !hasPicture {
		short, err := shortenFraction(c.env.state, timestamp)
		if err != nil {
			return nil, err
		}
		if !iso8601.MatchString(short) {
			return nil, &Error{Code: "D3110", Value: timestamp}
		}
		return parseISO8601(short), nil
	}
	return parseDateTime(c.env.state, timestamp, picture, c.env.state.timestamp)
}

func optString(args []any, i int) *string {
	if s, ok := strArg(args, i); ok {
		return &s
	}
	return nil
}

func fnFromMillis(c *callCtx, args []any) (any, error) {
	millis, ok := numArg(args, 0)
	if !ok {
		return nil, nil
	}
	return formatDateTime(c.env.state, millis, optString(args, 1), optString(args, 2))
}

func fnNow(c *callCtx, args []any) (any, error) {
	return formatDateTime(c.env.state, float64(c.env.state.timestamp.UnixMilli()), optString(args, 0), optString(args, 1))
}

func fnMillis(c *callCtx, _ []any) (any, error) {
	return float64(c.env.state.timestamp.UnixMilli()), nil
}
