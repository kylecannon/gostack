// Package persisttest checks a service's frozen snapshot fixtures against the
// types its Restore reads.
//
// A fixture that a test restores and saves back to the same bytes still misses
// a change to a member it never holds: a field left at its zero value is
// omitted, and an empty list never shows the members of its elements. Every
// check here walks the fixture beside the Go type, and fails for each member of
// a struct type of the service's own package that no object of that type in the
// fixture holds, so renaming one breaks a test.
package persisttest

import (
	"encoding"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// RequireEveryKey fails tb when the fixture at path, read as a T, misses a
// member of a struct type that T reaches. Only the struct types of T's package
// are walked, and unnamed ones: a type of another package, such as a
// generated API shape, a time, or a type with its own JSON methods, is a
// value.
func RequireEveryKey[T any](tb testing.TB, path string) {
	tb.Helper()

	data, err := os.ReadFile(path) //nolint:gosec // a fixture the test names
	if err != nil {
		tb.Fatalf("read %s: %v", path, err)
	}

	missing, err := MissingKeys(reflect.TypeFor[T](), data)
	if err != nil {
		tb.Fatalf("%s: %v", path, err)
	}

	if len(missing) > 0 {
		tb.Errorf("%s holds no member for each of these; populate them in the fixture:\n  %s",
			path, strings.Join(missing, "\n  "))
	}
}

// MissingKeys returns, as Type.member in order, the members of the struct types
// that root reaches which no object of that type in the JSON data holds.
func MissingKeys(root reflect.Type, data []byte) ([]string, error) {
	var doc any

	err := json.Unmarshal(data, &doc, jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}

	w := walker{pkg: named(root).PkgPath(), fields: map[reflect.Type][]field{}, seen: map[reflect.Type]map[string]bool{}}
	w.schema(root)
	w.walk(root, doc)

	var missing []string

	for t, fields := range w.fields {
		for _, f := range fields {
			if !w.seen[t][f.name] {
				missing = append(missing, typeName(t)+"."+f.name)
			}
		}
	}

	slices.Sort(missing)

	return missing, nil
}

// field is one JSON member of a struct type.
type field struct {
	name string
	typ  reflect.Type
}

type walker struct {
	pkg    string
	fields map[reflect.Type][]field
	seen   map[reflect.Type]map[string]bool
}

// schema records the members of every struct type t reaches.
func (w *walker) schema(t reflect.Type) {
	t = w.inner(t)
	if t == nil || t.Kind() != reflect.Struct {
		return
	}

	if _, done := w.fields[t]; done {
		return
	}

	fields := members(t)
	w.fields[t] = fields
	w.seen[t] = map[string]bool{}

	for _, f := range fields {
		w.schema(f.typ)
	}
}

// inner returns the struct type t holds, through pointers, slices, arrays and
// map values, or nil when it holds none this walk reads into.
func (w *walker) inner(t reflect.Type) reflect.Type {
	for {
		if value(t) {
			return nil
		}

		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			t = t.Elem()
		case reflect.Struct:
			if t.Name() != "" && t.PkgPath() != w.pkg {
				return nil
			}

			return t
		default:
			return nil
		}
	}
}

// walk marks the members v holds for t, and walks into them.
func (w *walker) walk(t reflect.Type, v any) {
	if v == nil || value(t) {
		return
	}

	switch t.Kind() {
	case reflect.Pointer:
		w.walk(t.Elem(), v)
	case reflect.Slice, reflect.Array:
		if list, ok := v.([]any); ok {
			for _, x := range list {
				w.walk(t.Elem(), x)
			}
		}
	case reflect.Map:
		if obj, ok := v.(map[string]any); ok {
			for _, x := range obj {
				w.walk(t.Elem(), x)
			}
		}
	case reflect.Struct:
		obj, ok := v.(map[string]any)
		if _, walked := w.fields[t]; !ok || !walked {
			return
		}

		for _, f := range w.fields[t] {
			if x, held := obj[f.name]; held {
				w.seen[t][f.name] = true
				w.walk(f.typ, x)
			}
		}
	default:
	}
}

var (
	marshaler       = reflect.TypeFor[json.Marshaler]()
	marshalerTo     = reflect.TypeFor[json.MarshalerTo]()
	unmarshaler     = reflect.TypeFor[json.Unmarshaler]()
	unmarshalerFrom = reflect.TypeFor[json.UnmarshalerFrom]()
	textMarshaler   = reflect.TypeFor[encoding.TextMarshaler]()
	textUnmarshaler = reflect.TypeFor[encoding.TextUnmarshaler]()
	rawValue        = reflect.TypeFor[jsontext.Value]()
)

// value reports whether t is read as one value: it has JSON or text methods of
// its own, or is raw JSON or bytes.
func value(t reflect.Type) bool {
	if t == rawValue || t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
		return true
	}

	methods := []reflect.Type{marshaler, marshalerTo, unmarshaler, unmarshalerFrom, textMarshaler, textUnmarshaler}

	for _, m := range methods {
		if t.Implements(m) || reflect.PointerTo(t).Implements(m) {
			return true
		}
	}

	return false
}

// members returns the JSON members of the struct type t, as json v2 names
// them: the tag's name or the field's, and the members of an embedded struct
// with no name of its own, or one tagged inline or embed, in its place.
func members(t reflect.Type) []field {
	var out []field

	for f := range t.Fields() {
		tag := f.Tag.Get("json")
		if tag == "-" || !f.IsExported() && !f.Anonymous {
			continue
		}

		name, opts, _ := strings.Cut(tag, ",")
		inline := slices.ContainsFunc(strings.Split(opts, ","), func(o string) bool { return o == "inline" || o == "embed" })

		ft := f.Type
		if ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}

		if inline || f.Anonymous && name == "" && ft.Kind() == reflect.Struct && !value(ft) {
			out = append(out, members(ft)...)

			continue
		}

		if !f.IsExported() {
			continue
		}

		if name == "" {
			name = f.Name
		}

		out = append(out, field{name: name, typ: f.Type})
	}

	return out
}

// named returns t without its pointers, slices, arrays and maps.
func named(t reflect.Type) reflect.Type {
	for {
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			t = t.Elem()
		default:
			return t
		}
	}
}

// typeName names t for a message, an unnamed struct by its members.
func typeName(t reflect.Type) string {
	if t.Name() != "" {
		return t.Name()
	}

	return "struct"
}
