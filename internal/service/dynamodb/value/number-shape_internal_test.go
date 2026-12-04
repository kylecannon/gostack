package value

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// canonicalShape refuses only text String does not write: a number whose
// text differs from its canonical form, written with a sign, an exponent, a
// leading or trailing zero or a bare point.
func Test_canonicalShape(t *testing.T) {
	t.Parallel()

	for _, text := range []string{"0", "7", "-7", "10", "100", "0.5", "-0.05", "12.34", "-0"} {
		assert.True(t, canonicalShape([]byte(text)), text)
	}

	for _, text := range []string{
		"", "-", "1.0", "1.50", "01", "-01", "00", "+1", "1e2", "1E2", ".5", "5.", "-.5", "1.", "0.", "1.2.3", " 1", "1 ",
		"1-", "0x1",
	} {
		assert.False(t, canonicalShape([]byte(text)), text)
	}
}

// FuzzCanonicalShape: every number String writes has the shape, so the check
// refuses no canonical number before it is parsed.
func FuzzCanonicalShape(f *testing.F) {
	for _, seed := range []string{
		"0", "1.50", "-0.000E+5", "1e5", ".5", "+5", "00012.3400", "1.23E-3", "-1E-130", "9.9E+125", "1E126",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, text string) {
		n, err := ParseNumber(text)
		if err != nil {
			return
		}

		canonical := n.String()
		if !canonicalShape([]byte(canonical)) {
			t.Fatalf("%q parses to %q, which the shape check refuses", text, canonical)
		}
	})
}
