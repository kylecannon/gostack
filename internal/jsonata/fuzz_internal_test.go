package jsonata

import (
	"errors"
	"testing"
)

// FuzzParse feeds arbitrary text to the parser. It must return an AST or a
// catalogued JSONata error, and never panic.
func FuzzParse(f *testing.F) {
	f.Add("a.b[0]")
	f.Add("/**//**//**/1 + 1 + 1")
	f.Add("((((x ?: y) ?: y) ?? y) ?: y)")
	f.Add("$match(s, /[\\s\\S]+/)")
	f.Fuzz(func(t *testing.T, src string) {
		ast, err := parse(src)
		if err == nil {
			if ast == nil {
				t.Fatalf("parse(%q) returned neither an AST nor an error", src)
			}
			return
		}
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("parse(%q) returned %T, not *Error", src, err)
		}
		if _, ok := errorCodes[e.Code]; !ok {
			t.Fatalf("parse(%q) returned uncatalogued code %q", src, e.Code)
		}
	})
}
