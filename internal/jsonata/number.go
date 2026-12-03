package jsonata

import (
	"errors"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// formatJSNumber is JavaScript's Number.prototype.toString(): the shortest
// digits that round-trip, written plainly from 1e-6 up to 1e21 and in
// exponent form outside that range.
func formatJSNumber(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		return "0"
	}
	abs := math.Abs(f)
	if abs >= 1e-6 && abs < 1e21 {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	s := strconv.FormatFloat(f, 'e', -1, 64)
	mant, exp, _ := strings.Cut(s, "e")
	sign := exp[0]
	exp = strings.TrimLeft(exp[1:], "0")
	if exp == "" {
		exp = "0"
	}
	return mant + "e" + string(sign) + exp
}

// toPrecision15 is Number(x.toPrecision(15)), which $string applies to every
// number that is not an integer.
func toPrecision15(f float64) float64 {
	r, err := strconv.ParseFloat(strconv.FormatFloat(f, 'g', 15, 64), 64)
	if err != nil {
		return f
	}
	return r
}

func isInteger(f float64) bool {
	return !math.IsInf(f, 0) && !math.IsNaN(f) && f == math.Trunc(f)
}

// formatRadix is Number.prototype.toString(radix) for an integer value. NaN
// and the infinities are written as JavaScript writes them in any radix.
func formatRadix(f float64, radix int) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return formatJSNumber(f)
	}
	if math.Abs(f) < 1<<62 {
		return strconv.FormatInt(int64(f), radix)
	}
	b, _ := big.NewFloat(f).Int(nil)
	return b.Text(radix)
}

// jsRound is Math.round: halves go up, toward positive infinity.
func jsRound(f float64) float64 {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return f
	}
	r := math.Floor(f + 0.5)
	if r == 0 && math.Signbit(f) {
		return math.Copysign(0, -1)
	}
	// f + 0.5 can round up for the largest double below 0.5.
	if r-f > 0.5 {
		r--
	}
	return r
}

// parseJSFloat is parseFloat() over the longest leading decimal literal.
func parseJSFloat(s string) float64 {
	s = strings.TrimLeft(s, " \t\n\r\v\f")
	end := 0
	if end < len(s) && (s[end] == '+' || s[end] == '-') {
		end++
	}
	if strings.HasPrefix(s[end:], "Infinity") {
		if s[0] == '-' {
			return math.Inf(-1)
		}
		return math.Inf(1)
	}
	digits := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
		digits++
	}
	if end < len(s) && s[end] == '.' {
		end++
		for end < len(s) && s[end] >= '0' && s[end] <= '9' {
			end++
			digits++
		}
	}
	if digits == 0 {
		return math.NaN()
	}
	if end < len(s) && (s[end] == 'e' || s[end] == 'E') {
		e := end + 1
		if e < len(s) && (s[e] == '+' || s[e] == '-') {
			e++
		}
		if e < len(s) && s[e] >= '0' && s[e] <= '9' {
			for e < len(s) && s[e] >= '0' && s[e] <= '9' {
				e++
			}
			end = e
		}
	}
	f, err := strconv.ParseFloat(s[:end], 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return f
		}
		return math.NaN()
	}
	return f
}

// decimal is utils.decimalDigits' {digits, exponent}: value = digits × 10^exponent.
type decimal struct {
	digits   string
	exponent int
}

func decimalDigits(value float64) decimal {
	s := formatJSNumber(math.Abs(value))
	mant, expPart, hasExp := strings.Cut(s, "e")
	intPart, fraction, _ := strings.Cut(mant, ".")
	digits := strings.TrimLeft(intPart+fraction, "0")
	if digits == "" {
		return decimal{digits: "0"}
	}
	exp := 0
	if hasExp {
		exp, _ = strconv.Atoi(strings.TrimPrefix(expPart, "+"))
	}
	return decimal{digits: digits, exponent: exp - len(fraction)}
}

func zeros(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("0", n)
}

// roundDecimalDigits rounds to dp places, half to even.
func roundDecimalDigits(n decimal, dp int) decimal {
	drop := -n.exponent - dp
	if drop <= 0 {
		return n
	}
	digits := zeros(drop-len(n.digits)) + n.digits
	kept := digits[:len(digits)-drop]
	dropped := digits[len(digits)-drop:]
	lastKept := 0
	if kept != "" {
		lastKept = int(kept[len(kept)-1] - '0')
	}
	if dropped[0] > '5' || (dropped[0] == '5' && (strings.ContainsAny(dropped[1:], "123456789") || lastKept%2 == 1)) {
		i := len(kept) - 1
		for i >= 0 && kept[i] == '9' {
			i--
		}
		if i < 0 {
			kept = "1" + zeros(len(kept))
		} else {
			kept = kept[:i] + string(kept[i]+1) + zeros(len(kept)-i-1)
		}
	}
	kept = strings.TrimLeft(kept, "0")
	if kept == "" {
		kept = "0"
	}
	return decimal{digits: kept, exponent: -dp}
}

func decimalDigitsToString(n decimal, dp int) string {
	digits := n.digits
	var integer, fraction string
	if n.exponent >= 0 {
		integer = digits + zeros(n.exponent)
	} else {
		digits = zeros(-n.exponent-len(digits)) + digits
		integer = digits[:len(digits)+n.exponent]
		fraction = digits[len(digits)+n.exponent:]
	}
	integer = strings.TrimLeft(integer, "0")
	if integer == "" {
		integer = "0"
	}
	fraction += zeros(dp - len(fraction))
	if dp > 0 {
		return integer + "." + fraction
	}
	return integer
}
