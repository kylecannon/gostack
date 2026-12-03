package jsonata

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// suiteDir is the JSONata 2.3.0 test suite, vendored by
// scripts/vendor-specs.sh.
const suiteDir = "../../specs/jsonata/test-suite"

// suiteCases is the number of cases in the vendored suite.
const suiteCases = 1972

// suiteExclusions are the cases this evaluator does not pass, keyed by
// group/file, with [i] for a case inside a file that holds several. A case
// listed here that passes fails the test, so the list cannot go stale.
var suiteExclusions = map[string]string{}

type suiteCase struct {
	name string
	spec *Object
}

func loadSuite(t *testing.T) ([]suiteCase, map[string]any) {
	t.Helper()
	datasets := map[string]any{}
	files, err := filepath.Glob(filepath.Join(suiteDir, "datasets", "*.json"))
	require.NoError(t, err)
	for _, f := range files {
		data, rerr := os.ReadFile(f)
		require.NoError(t, rerr)
		v, derr := DecodeJSON(data)
		require.NoError(t, derr, f)
		datasets[strings.TrimSuffix(filepath.Base(f), ".json")] = v
	}

	var cases []suiteCase
	groups, err := os.ReadDir(filepath.Join(suiteDir, "groups"))
	require.NoError(t, err)
	for _, g := range groups {
		if !g.IsDir() {
			continue
		}
		dir := filepath.Join(suiteDir, "groups", g.Name())
		files, err := filepath.Glob(filepath.Join(dir, "*.json"))
		require.NoError(t, err)
		for _, f := range files {
			data, err := os.ReadFile(f)
			require.NoError(t, err)
			v, err := DecodeJSON(data)
			require.NoError(t, err, f)
			base := g.Name() + "/" + strings.TrimSuffix(filepath.Base(f), ".json")
			switch spec := v.(type) {
			case *Object:
				cases = append(cases, suiteCase{base, spec})
			case *Array:
				for i, it := range spec.Items {
					o, ok := it.(*Object)
					require.True(t, ok, f)
					cases = append(cases, suiteCase{fmt.Sprintf("%s[%d]", base, i), o})
				}
			default:
			}
		}
	}
	return cases, datasets
}

// runSuiteCase reports why a case fails, or nil when it passes.
func runSuiteCase(c suiteCase, datasets map[string]any, dir string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	spec := c.spec
	expr, _ := spec.vals["expr"].(string)
	if f, ok := spec.vals["expr-file"].(string); ok {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			return fmt.Errorf("read %s: %w", f, err)
		}
		expr = string(data)
	}
	code, hasCode := spec.vals["code"].(string)

	opts := Options{}
	timelimit, hasTime := spec.vals["timelimit"].(float64)
	depth, hasDepth := spec.vals["depth"].(float64)
	if hasTime && hasDepth {
		opts = Options{Timeout: time.Duration(timelimit) * time.Millisecond, MaxDepth: int(depth)}
	}

	compiled, cerr := Compile(expr, opts)
	if cerr != nil {
		if !hasCode {
			return fmt.Errorf("unexpected compile error: %w", cerr)
		}
		return matchCode(cerr, code, spec)
	}

	var input any
	if d, ok := spec.vals["data"]; ok {
		input = d
	} else if ds, ok := spec.vals["dataset"]; ok {
		if name, ok := ds.(string); ok {
			input, ok = datasets[name]
			if !ok {
				return fmt.Errorf("unknown dataset %s", name)
			}
		}
	}
	bindings := map[string]any{}
	if b, ok := spec.vals["bindings"].(*Object); ok {
		for _, k := range b.keys {
			bindings[k] = b.vals[k]
		}
	}

	// The deadline turns a case that never ends into a failure.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	watchdog := time.AfterFunc(30*time.Second, func() { panic("case " + c.name + " is still running after 30s") })
	defer watchdog.Stop()
	result, eerr := compiled.Evaluate(ctx, input, bindings)
	switch {
	case spec.has("undefinedResult"):
		if eerr != nil {
			return fmt.Errorf("unexpected error: %w", eerr)
		}
		if result != nil {
			return fmt.Errorf("want undefined, got %s", show(result))
		}
	case spec.has("result"):
		if eerr != nil {
			return fmt.Errorf("unexpected error: %w", eerr)
		}
		want := spec.vals["result"]
		if !sameJSON(result, want) {
			return fmt.Errorf("want %s, got %s", show(want), show(result))
		}
	case spec.has("error"):
		if eerr == nil {
			return fmt.Errorf("want error, got %s", show(result))
		}
		var je *Error
		if !errors.As(eerr, &je) {
			return fmt.Errorf("want a JSONata error, got %w", eerr)
		}
		want, _ := spec.vals["error"].(*Object)
		for _, k := range want.keys {
			if !sameJSON(errorField(je, k), want.vals[k]) {
				return fmt.Errorf("error %s: want %s, got %s (%w)", k, show(want.vals[k]), show(errorField(je, k)), je)
			}
		}
	case hasCode:
		if eerr == nil {
			return fmt.Errorf("want error %s, got %s", code, show(result))
		}
		return matchCode(eerr, code, nil)
	default:
		return errors.New("nothing to test")
	}
	return nil
}

func (o *Object) has(key string) bool {
	_, ok := o.vals[key]
	return ok
}

func matchCode(err error, code string, spec *Object) error {
	var je *Error
	if !errors.As(err, &je) {
		return fmt.Errorf("want %s, got %w", code, err)
	}
	got := je.Code
	if code == "U1001" && (got == "D1011" || got == "D1012") {
		got = code
	}
	if got != code {
		return fmt.Errorf("want %s, got %w", code, err)
	}
	if spec != nil && spec.has("token") && !sameJSON(je.Token, spec.vals["token"]) {
		return fmt.Errorf("token: want %s, got %s", show(spec.vals["token"]), show(je.Token))
	}
	return nil
}

func errorField(e *Error, name string) any {
	switch name {
	case "code":
		return e.Code
	case "message":
		e.populate()
		return e.Message
	case "position":
		if !e.hasPosition {
			return nil
		}
		return float64(e.Position)
	case "functionName":
		return e.Function
	}
	return e.field(name)
}

// sameJSON is chai's deep equality over the value model: null and
// undefined differ, object key order does not matter, and a function
// equals nothing in JSON.
func sameJSON(got, want any) bool {
	switch w := want.(type) {
	case nil:
		return got == nil
	case Null:
		_, ok := got.(Null)
		return ok
	case float64:
		g, ok := got.(float64)
		return ok && (g == w || math.IsNaN(g) && math.IsNaN(w))
	case string, bool:
		return got == want
	case *Array:
		g, ok := got.(*Array)
		if !ok || len(g.Items) != len(w.Items) {
			return false
		}
		for i := range w.Items {
			if !sameJSON(g.Items[i], w.Items[i]) {
				return false
			}
		}
		return true
	case *Object:
		g, ok := got.(*Object)
		if !ok || g.Len() != w.Len() {
			return false
		}
		for _, k := range w.keys {
			gv, ok := g.vals[k]
			if !ok || !sameJSON(gv, w.vals[k]) {
				return false
			}
		}
		return true
	}
	return false
}

func show(v any) string {
	s, err := stringify(v, false, DefaultMaxLength)
	if err != nil {
		return fmt.Sprintf("%#v", v)
	}
	return s
}

func Test_jsonataSuite(t *testing.T) {
	cases, datasets := loadSuite(t)
	require.Len(t, cases, suiteCases)

	passed := 0
	var excluded []string
	for _, c := range cases {
		group, _, _ := strings.Cut(c.name, "/")
		err := runSuiteCase(c, datasets, filepath.Join(suiteDir, "groups", group))
		reason, isExcluded := suiteExclusions[c.name]
		switch {
		case err == nil && isExcluded:
			t.Errorf("%s passes; remove it from suiteExclusions", c.name)
		case err == nil:
			passed++
		case isExcluded:
			excluded = append(excluded, c.name+": "+reason)
		default:
			expr, _ := c.spec.vals["expr"].(string)
			t.Errorf("%s: %s\n\texpr: %s", c.name, err, expr)
		}
	}
	slices.Sort(excluded)
	t.Logf("JSONata %d cases: %d passed, %d excluded", len(cases), passed, len(excluded))
	for _, e := range excluded {
		t.Logf("excluded %s", e)
	}
	for name := range suiteExclusions {
		if !slices.ContainsFunc(cases, func(c suiteCase) bool { return c.name == name }) {
			t.Errorf("suiteExclusions names %s, which is not in the suite", name)
		}
	}
}
