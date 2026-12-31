package jsonata

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func mustDecode(t *testing.T, s string) any {
	t.Helper()
	v, err := DecodeJSON([]byte(s))
	require.NoError(t, err)
	return v
}

func evalString(t *testing.T, expr string, input any, bindings map[string]any) (any, error) {
	t.Helper()
	e, err := Compile(expr, Options{})
	require.NoError(t, err)
	return e.Evaluate(context.Background(), input, bindings)
}

// requireCode asserts that err is a JSONata error with code.
func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	var e *Error
	require.ErrorAs(t, err, &e)
	require.Equal(t, code, e.Code, e.Message)
}

func Test_Compile_syntaxError(t *testing.T) {
	_, err := Compile("a.(b", Options{})
	requireCode(t, err, "S0203")
	require.Equal(t, `Expected ")" before end of expression`, asError(err).Message)
}

func Test_Expression_Evaluate(t *testing.T) {
	tests := []struct {
		name     string
		expr     string
		input    string
		bindings map[string]any
		want     string
	}{
		{name: "path", expr: "a.b", input: `{"a":{"b":[1,2]}}`, want: `[1,2]`},
		{name: "binding", expr: "$x + a", input: `{"a":1}`, bindings: map[string]any{"x": 2.0}, want: `3`},
		{name: "array input is one value", expr: "$count($)", input: `[1,2,3]`, want: `3`},
		{name: "key order is kept", expr: "$keys($)", input: `{"z":1,"a":2}`, want: `["z","a"]`},
		{name: "null", expr: "a", input: `{"a":null}`, want: `null`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := evalString(t, tt.expr, mustDecode(t, tt.input), tt.bindings)
			require.NoError(t, err)
			require.True(t, sameJSON(got, mustDecode(t, tt.want)), "got %s", show(got))
		})
	}
}

func Test_Expression_EvaluateUndefined(t *testing.T) {
	got, err := evalString(t, "missing", mustDecode(t, `{"a":1}`), nil)
	require.NoError(t, err)
	require.Nil(t, got)
}

func Test_Expression_AssignAndRegisterFunction(t *testing.T) {
	e, err := Compile("$double($base)", Options{})
	require.NoError(t, err)
	e.Assign("base", 21.0)
	require.NoError(t, e.RegisterFunction("double", "<n:n>", func(_ context.Context, args []any) (any, error) {
		n, _ := args[0].(float64)
		return n * 2, nil
	}))
	got, err := e.Evaluate(context.Background(), nil, nil)
	require.NoError(t, err)
	require.InDelta(t, 42.0, got, 0)

	_, err = e.Evaluate(context.Background(), nil, map[string]any{"base": "x"})
	requireCode(t, err, "T0410")

	requireCode(t, e.RegisterFunction("bad", "<(s<n>)>", nil), "S0402")
}

// Test_RegisterFunction_context holds a registered function to a context
// that ends with the evaluation, and the evaluation to checking the time
// as the function returns.
func Test_RegisterFunction_context(t *testing.T) {
	e, err := Compile("$host()", Options{Timeout: time.Hour})
	require.NoError(t, err)
	var deadline time.Time
	var hasDeadline bool
	var ctxErr func() error
	require.NoError(t, e.RegisterFunction("host", "", func(ctx context.Context, _ []any) (any, error) {
		deadline, hasDeadline = ctx.Deadline()
		ctxErr = ctx.Err
		return "ok", nil
	}))
	quits, err := Compile("$quit()", Options{})
	require.NoError(t, err)
	require.NoError(t, quits.RegisterFunction("quit", "", func(ctx context.Context, _ []any) (any, error) {
		return nil, ctx.Err()
	}))

	before := time.Now()
	v, err := e.Evaluate(context.Background(), nil, nil)
	after := time.Now()
	require.NoError(t, err)
	require.Equal(t, "ok", v)
	require.True(t, hasDeadline, "the timeout is the function's deadline")
	require.False(t, deadline.Before(before.Add(time.Hour)) || deadline.After(after.Add(time.Hour)))
	require.ErrorIs(t, ctxErr(), context.Canceled, "the context ends with the evaluation")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = e.Evaluate(ctx, nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, ctxErr(), context.Canceled)

	// The time ran out while the function ran: its result is dropped.
	_, err = e.runIn(loopState(0), nil, nil)
	requireCode(t, err, "D1012")
	require.ErrorIs(t, ctxErr(), context.DeadlineExceeded)

	// A function that stops on its context's end is the timeout too.
	_, err = quits.runIn(loopState(0), nil, nil)
	requireCode(t, err, "D1012")
}

// Test_RegisterFunction_atTheDeadline has a registered function return at
// the instant its context ends, which only a fake clock can do: that is the
// timeout, whatever the function returned.
func Test_RegisterFunction_atTheDeadline(t *testing.T) {
	for name, fn := range map[string]func(ctx context.Context) (any, error){
		"a value":           func(context.Context) (any, error) { return "ok", nil },
		"the context's end": func(ctx context.Context) (any, error) { return nil, ctx.Err() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e, err := Compile("$host()", Options{Timeout: time.Second})
				require.NoError(t, err)
				require.NoError(t, e.RegisterFunction("host", "", func(ctx context.Context, _ []any) (any, error) {
					<-ctx.Done()
					return fn(ctx)
				}))
				_, err = e.Evaluate(t.Context(), nil, nil)
				requireCode(t, err, "D1012")
			})
		})
	}
}

func Test_Expression_guardrails(t *testing.T) {
	loop := "($f := function($n){ $n + $f($n) }; $f(1))"
	e, err := Compile(loop, Options{MaxDepth: 50})
	require.NoError(t, err)
	_, err = e.Evaluate(context.Background(), nil, nil)
	requireCode(t, err, "D1011")
	require.InDelta(t, 50.0, asError(err).Value, 0)

	_, err = evalString(t, loop, nil, nil)
	requireCode(t, err, "D1011")

	spin := "($f := function($n){ $f($n + 1) }; $f(0))"
	e, err = Compile(spin, Options{Timeout: 50 * time.Millisecond})
	require.NoError(t, err)
	_, err = e.Evaluate(context.Background(), nil, nil)
	requireCode(t, err, "D1012")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e, err = Compile(spin, Options{})
	require.NoError(t, err)
	_, err = e.Evaluate(ctx, nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	var je *Error
	require.NotErrorAs(t, err, &je, "a cancelled context is not a timeout")
}

// Test_eval_timeout holds a timeout inside $eval, in the parse or the
// evaluation, to D1012 rather than the error of an expression $eval ran.
func Test_eval_timeout(t *testing.T) {
	for name, src := range map[string]string{
		// Under 1 MiB, so $eval's up-front charge for the scan does not
		// look at the clock, and false and [...] has nothing to evaluate.
		"parse":    "false and [" + strings.Repeat("1,", 1<<18) + "1]",
		"evaluate": "($f := function($n){ $f($n + 1) }; $f(0))",
	} {
		t.Run(name, func(t *testing.T) {
			e, err := Compile("$eval($src)", Options{})
			require.NoError(t, err)
			_, err = e.runIn(loopState(0), nil, map[string]any{"src": src})
			requireCode(t, err, "D1012")
		})
	}
}

// Test_Expression_contextDeadline holds a context's deadline to the
// timeout's error, D1012, which still reads as the context's.
func Test_Expression_contextDeadline(t *testing.T) {
	spin := "($f := function($n){ $f($n + 1) }; $f(0))"
	e, err := Compile(spin, Options{})
	require.NoError(t, err)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err = e.Evaluate(ctx, nil, nil)
	requireCode(t, err, "D1012")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.InDelta(t, 0.0, asError(err).Value, 0, "a deadline before the start has no time")
}

func Test_now_isFixedPerEvaluation(t *testing.T) {
	got, err := evalString(t, "[$millis(), $millis(), $toMillis($now())]", nil, nil)
	require.NoError(t, err)
	arr, ok := got.(*Array)
	require.True(t, ok, "got %s", show(got))
	items := arr.Items
	require.Equal(t, items[0], items[1])
	require.Equal(t, items[0], items[2])
	require.InDelta(t, float64(time.Now().UnixMilli()), items[0], float64(time.Minute.Milliseconds()))
}

func Test_loneSurrogate(t *testing.T) {
	_, err := evalString(t, `$encodeUrlComponent("\ud800")`, nil, nil)
	requireCode(t, err, "D3140")

	got, err := evalString(t, `$length("a\ud800b")`, nil, nil)
	require.NoError(t, err)
	require.InDelta(t, 3.0, got, 0)

	v := mustDecode(t, `"\ud800x"`)
	s, err := stringify(v, DefaultMaxLength)
	require.NoError(t, err)
	require.Equal(t, `"\ud800x"`, s)
}

func Test_regex_unsupportedSyntax(t *testing.T) {
	for _, expr := range []string{`/(?=a)/`, `/(?<!a)b/`, `/(a)\1/`, `/(?<n>a)\k<n>/`} {
		_, err := Compile(expr, Options{})
		requireCode(t, err, "S0303")
	}
}

func Test_regex_matchesLikeJavaScript(t *testing.T) {
	tests := []struct {
		expr string
		want string
	}{
		{`$match("a1 b22", /[a-z](\d+)/).groups[0]`, `["1","22"]`},
		{`$replace("x.y", /./, "-")`, `"---"`},
		{`$split("a\u00a0b c", /\s/)`, `["a","b","c"]`},
		{`$match("ab\nab", /^a/m).index`, `[0,3]`},
		{`$replace("😀a😀a", /a/, "b")`, `"😀b😀b"`},
		{`$match("😀a", /a/).index`, `2`},
	}
	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			got, err := evalString(t, tt.expr, nil, nil)
			require.NoError(t, err)
			require.True(t, sameJSON(got, mustDecode(t, tt.want)), "got %s", show(got))
		})
	}
}

func Test_DecodeJSON_rejects(t *testing.T) {
	for _, in := range []string{``, `{`, `[1,]`, `{"a" 1}`, `01`, `1.`, `"\x"`, `"a`, `nul`, `1 2`, "\"\xff\""} {
		_, err := DecodeJSON([]byte(in))
		require.Error(t, err, in)
	}
}

func Test_ToGo_FromGo(t *testing.T) {
	in := map[string]any{"b": []any{1, "x", nil, true}, "a": map[string]any{"c": 2.5}}
	got, err := evalString(t, "$", FromGo(in), nil)
	require.NoError(t, err)
	require.Equal(t, map[string]any{"b": []any{1.0, "x", nil, true}, "a": map[string]any{"c": 2.5}}, ToGo(got))
}
