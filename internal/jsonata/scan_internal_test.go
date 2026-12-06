package jsonata

import (
	"math"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The scans tested here replace a regular expression with a loop that
// ticks. Each test holds a scan to the pattern it replaced, on every string
// of a few symbols from an alphabet that reaches each of its branches.

// allStrings is every string of up to n symbols from alphabet.
func allStrings(alphabet []string, n int) []string {
	size, width := 1, 1
	for range n {
		width *= len(alphabet)
		size += width
	}
	out := make([]string, 1, size)
	level := []string{""}
	for range n {
		next := make([]string, 0, len(level)*len(alphabet))
		for _, s := range level {
			for _, a := range alphabet {
				next = append(next, s+a)
			}
		}
		out = append(out, next...)
		level = next
	}
	return out
}

// callScan calls a builtin's body in an evaluation that does not stop.
func callScan(t *testing.T, fn func(*callCtx, []any) (any, error), args ...any) any {
	t.Helper()
	st := loopState(math.MaxInt)
	v, err := fn(&callCtx{env: newFrame(&frame{state: st, global: builtins})}, args)
	require.NoError(t, err)
	return v
}

func Test_trim_matchesPattern(t *testing.T) {
	run := regexp.MustCompile(`[ \t\n\r]+`)
	for _, s := range allStrings([]string{" ", "\t", "\n", "\r", "\f", "a", "é"}, 5) {
		want := strings.TrimSuffix(strings.TrimPrefix(run.ReplaceAllString(s, " "), " "), " ")
		require.Equal(t, want, callScan(t, fnTrim, s), "%q", s)
	}
}

func Test_number_matchesPatterns(t *testing.T) {
	decimal := regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?([Ee][-+]?[0-9]+)?$`)
	prefixed := regexp.MustCompile(`^(0[xX][0-9A-Fa-f]+)|(0[oO][0-7]+)|(0[bB][0-1]+)$`)
	inputs := allStrings([]string{"0", "1", "8", "x", "o", "b", "-", "+", ".", "e"}, 5)
	inputs = append(inputs, "0X1", "0O7", "0B1", "1E5", "a0B1", "0xg", "0Xf", "0xF", "x0o7x", "1.5E+3")
	for _, s := range inputs {
		got, err := isDecimalNumber(nil, s)
		require.NoError(t, err)
		require.Equal(t, decimal.MatchString(s), got, "decimal %q", s)
		require.Equal(t, prefixed.MatchString(s), isPrefixedNumber(s), "prefixed %q", s)
	}
}

func Test_wordsToNumber_matchesSplit(t *testing.T) {
	split := regexp.MustCompile(`,\s|\sand\s|[\s\\-]`)
	// reference is wordsToNumber as it was, splitting with the pattern.
	reference := func(text string) float64 {
		segs := []float64{0}
		for _, part := range split.Split(text, -1) {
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
		}
		result := 0.0
		for _, s := range segs {
			result += s
		}
		return result
	}
	alphabet := []string{"one", "hundred", "thousand", "and", " ", ",", "-", "\\", "\t"}
	for _, s := range allStrings(alphabet, 5) {
		want, got := reference(s), wordsToNumber(nil, s)
		require.True(t, want == got || math.IsNaN(want) && math.IsNaN(got), "%q: want %v, got %v", s, want, got)
	}
}

func Test_shortenFraction_keepsTheMatch(t *testing.T) {
	heads := []string{"2020", "2020-01-02", "2020-01-02T03:04:05", "20.20", "x"}
	tails := []string{"", "Z", "+01:00", "x", ".5", "1"}
	for _, head := range heads {
		for digits := -1; digits <= 8; digits++ {
			for _, tail := range tails {
				s := head + tail
				if digits >= 0 {
					s = head + "." + "123456789"[:digits] + tail
				}
				short, err := shortenFraction(nil, s)
				require.NoError(t, err)
				match := iso8601.MatchString(s)
				require.Equal(t, match, iso8601.MatchString(short), "%q", s)
				if match {
					want, got := parseISO8601(s), parseISO8601(short)
					require.True(t, want == got || math.IsNaN(want) && math.IsNaN(got), "%q: want %v, got %v", s, want, got)
				}
			}
		}
	}
}
