package jsonata

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// hostileEnv names the case a child process of Test_hostileExpressions
// runs. Each expression that once hung, panicked, overflowed the stack or
// allocated without bound runs in its own child, so that a regression
// fails one case instead of taking the test binary down with it.
const hostileEnv = "JSONATA_HOSTILE_CASE"

// hostileHeapLimit is the live heap past which a child gives up: well
// above what any bounded case needs, well below what the machine has.
const hostileHeapLimit = 1 << 30

type hostileCase struct {
	name string
	expr string
	// want is the error code the case must fail with, or "=" and the JSON
	// of the result it must return.
	want string
	// timeout is Options.Timeout; zero is 2s. Cases that must finish with a
	// result get longer, since the race detector slows them several times.
	timeout   time.Duration
	maxLength int
	// compile marks a case whose error comes from Compile.
	compile bool
	// each, when set, replaces expr: every expression in it must end in a
	// result or a JSONata error, and the case's result is "ok".
	each []string
}

// edgeNumbers are the numbers that break a float-to-int conversion or a
// loop that steps by one.
var edgeNumbers = []string{"0/0", "1/0", "-1/0", "1e300", "-1e300", "-0.5", "4294967297", "9007199254740993"}

// edgeCalls are the builtins that take a number from the expression, with
// X where the number goes.
var edgeCalls = []string{
	`$substring("abcdef", X)`, `$substring("abcdef", 1, X)`, `$pad("a", X)`, `$pad("a", X, "xy")`,
	`$formatBase(X)`, `$formatBase(5, X)`, `$formatInteger(X, '#0')`, `$formatInteger(X, 'w')`,
	`$formatInteger(X, 'a')`, `$formatInteger(X, 'I')`, `$formatInteger(X, 'W;o')`,
	`$formatNumber(X, '#,##0.00')`, `$formatNumber(X, '0.0e0')`, `$formatNumber(X, '00%')`,
	`$fromMillis(X)`, `$fromMillis(X, '[Y][M][D][H][m][s][f][Z][z][F][x]')`, `$fromMillis(X, '[Y,2][MNn,3-5][f001]')`,
	`$round(1.5, X)`, `$round(X, 2)`, `$power(X, 0.5)`, `$sqrt(X)`, `$floor(X)`, `$ceil(X)`, `$abs(X)`,
	`$split("a,b,c", ",", X)`, `$split("a,b,c", /,/, X)`, `$match("aaa", /a/, X)`,
	`$replace("aaa", "a", "b", X)`, `$replace("aaa", /a/, "b", X)`, `[1, 2, 3][X]`, `[1, 2, 3][$x]`,
	`$string(X)`, `$number($string(X))`, `[X..3]`, `$sort([X, 1])`, `$sum([X, 1])`, `$max([X, 1])`,
	`$average([X])`, `$toMillis("2020-01-01", "[Y]") + X`, `$formatInteger(5, '#' & $string(X))`,
	`$sift({"a": 1}, function($v, $k){ X })`, `$zip([1], [X])`, `$single([X])`, `$string([X])`,
	`{"a": X} ~> |$|{"b": X}|`, `$eval("X")`, `$base64encode($string(X))`, `$encodeUrl($string(X))`,
}

func edgeExpressions() []string {
	out := make([]string, 0, len(edgeNumbers)*len(edgeCalls))
	for _, call := range edgeCalls {
		for _, n := range edgeNumbers {
			out = append(out, "($x := "+n+"; "+strings.ReplaceAll(call, "X", "("+n+")")+")")
		}
	}
	return out
}

// dag nests 48 objects that each hold the one before twice, so the value
// takes 48 allocations and 2^48 values written out.
const dag = `$reduce([1..48], function($acc, $v){ {"a": $acc, "b": $acc} }, 1)`

// transformMany stores one array of ten million numbers into each of 100000
// matched objects, so the cycle check walks 10^12 members unless it ticks.
const transformMany = `($v := [1..10000000]; {"m": [1..100000].{"n": $}} ~> |m|{"x": $v}|)`

// sharedArray nests 64 arrays that each hold the one before twice around
// leaf, so the value takes 64 allocations and a walk that does not notice
// the shared parts makes 2^64 steps.
func sharedArray(leaf string) string {
	return `$reduce([1..64], function($a, $v){ [[$a], [$a]] }, ` + leaf + `)`
}

// slow is a case that must finish, given 30s since the race detector slows
// it several times. The 30s is a guard against a hang, the regression these
// cases exist for, not a measure of speed.
func slow(name, expr, want string) hostileCase {
	return hostileCase{name: name, expr: expr, want: want, timeout: 30 * time.Second}
}

func hostileCases() []hostileCase {
	elvis := "x"
	for range 40 {
		elvis = "(" + elvis + " ?: y)"
	}
	return []hostileCase{
		{name: "transform cycle", expr: `{} ~> |$|{"self": $}|`, want: "D1015"},
		{name: "transform cycle through array", expr: `{"a": {}} ~> |a|{"l": [$]}|`, want: "D1015"},
		{name: "formatInteger infinite words", expr: `$formatInteger(1/0, 'w')`, want: "D1001"},
		{name: "formatInteger infinite letters", expr: `$formatInteger(1/0, 'a')`, want: "D1001"},
		{name: "formatInteger infinite decimal", expr: `$formatInteger(-1/0, '0')`, want: `="-Infinity"`},
		slow("nested eval error", `($e := '$eval($e)'; $eval($e))`, "D3121"),
		{name: "range at 2^53", expr: `[$power(2, 53)..$power(2, 53)]`, want: "=[9007199254740992]"},
		slow("distinct of many numbers", `$count($distinct([1..2000000]))`, "=2000000"),
		{name: "distinct of many objects", expr: `$count($distinct([1..200000].{"a": $}))`, want: "D1012"},
		{name: "formatBase NaN", expr: `$formatBase(0/0)`, want: `="NaN"`},
		{name: "formatBase NaN radix", expr: `$formatBase(5, 0/0)`, want: "D3100"},
		{name: "fromMillis negative name width", expr: `$fromMillis(0, '[MNn,1--3]')`, want: `=""`},
		{name: "pad NaN width", expr: `$pad("a", 0/0)`, want: `="a"`},
		slow("pad with a long pad string", `$length($pad("a", 10000000, $pad("", 1000, "x")))`, "=10000000"),
		{
			name: "reduce doubling a string",
			expr: `$reduce([1..64], function($acc, $v){ $acc & $acc }, "x")`, want: "D2017",
		},
		{
			name: "reduce doubling with join",
			expr: `$reduce([1..64], function($acc, $v){ $join([$acc, $acc]) }, "x")`, want: "D2017",
		},
		{
			name: "reduce doubling with append",
			expr: `$count($reduce([1..64], function($acc, $v){ $append($acc, $acc) }, [1]))`, want: "D2015",
		},
		slow("string of a shared value", "$string("+dag+")", "D2017"),
		{name: "result of a shared value", expr: dag, want: "D2015"},
		{name: "equality of shared values", expr: "(" + dag + " = " + dag + ")", want: "D1012"},
		{name: "distinct of shared values", expr: "$count($distinct([" + dag + ", " + dag + "]))", want: "D1012"},
		slow("deep result", `$reduce([1..200000], function($acc, $v){ {"a": $acc} }, 1)`, "D1011"),
		slow("string of a deep value", `$string($reduce([1..200000], function($acc, $v){ {"a": $acc} }, 1))`, "D1011"),
		slow("contextual regex walked to the end", `$count($match($pad("", 400000, "a "), /\ba/))`, "=200000"),
		slow("regex over non-ASCII walked to the end", `$count($match($pad("", 400000, "é "), /é/))`, "=200000"),
		slow("replace over non-ASCII to the end", `$length($replace($pad("", 400000, "é "), /é/, "e"))`, "=400000"),
		slow("many comments", strings.Repeat("/**/", 2000000)+"1", "=1"),
		{name: "nested elvis", expr: elvis, want: "D1011", compile: true},
		{name: "edge numbers in every numeric builtin", each: edgeExpressions(), want: "ok", timeout: 5 * time.Second},
		{name: "transform storing a large value many times", expr: transformMany, want: "D1012"},
		slow("tuple steps past the length limit", `($x := [1..3000]; $count($x@$a.$x@$b))`, "D2015"),
		slow("index steps past the length limit", `($x := [1..3000]; $count($x#$i.$x#$j))`, "D2015"),
		slow("index of a long array", `($x := [1..2000000]; $count($x#$i))`, "D2015"),
		{
			name: "index of a long sorted array",
			expr: `($x := [1..1100000]; $count($x^($)#$i))`,
			want: "D2015", timeout: 30 * time.Second,
		},
		{name: "boolean of a shared array", expr: "(" + sharedArray("[0]") + ") ? 1 : 0", want: "=0"},
		{name: "keys of a shared array", expr: "$keys(" + sharedArray(`[{"k": 1}]`) + ")", want: `="k"`},
		slow("boolean of a deep array", `$boolean($reduce([1..1000000], function($a, $v){ [[$a]] }, [0]))`, "D1011"),
		slow("keys of a deep array", `$keys($reduce([1..1000000], function($a, $v){ [[$a]] }, [{"k": 1}]))`, "D1011"),
		{
			name: "split into characters past the length limit",
			expr: `($s := $pad("", 10000000, "a"); $count($split($s & $s & $s & $s & $s & $s, "")))`, want: "D2015",
		},
		{
			name: "formatInteger with many separators",
			expr: `$formatInteger(1, $pad("", 400000, "000,") & "000")`,
			want: "D3143",
		},
		{
			name: "formatNumber with many separators",
			expr: `$formatNumber(1, $pad("", 400000, "000,") & "000")`,
			want: "D3143",
		},
		{
			name: "fromMillis with a long component",
			expr: `$fromMillis(0, "[Y" & $pad("", 400000, "000,") & "000]")`,
			want: "D3143",
		},
		{
			name: "formatInteger at the picture bound",
			expr: `$length($formatInteger(1, $pad("", 4092, "000,") & "000"))`,
			want: "=4095",
		},
		{
			name: "formatInteger with many optional separators",
			expr: `$formatInteger(1, $pad("", 20000, "#,") & "#0")`,
			want: "D3143",
		},
		{name: "parseInteger with a long picture", expr: `$parseInteger("1", $pad("", 20000, "#") & "0")`, want: "=1"},
		slow("lookup of one large array many times",
			`($o := {"a": [1..10000000]}; $count($lookup([1..1000].($o), "a")))`, "D2015"),
		slow("fromMillis with many fractional-second separators",
			`$length($fromMillis(0, "[f" & $pad("", 1000000, "x") & "0]"))`, "D2017"),
		slow("fromMillis with many components",
			`($p := $pad("", 9999999, "[Y]"); $length($fromMillis(0, $p & $p)))`, "D2017"),
		{
			name:      "split on a contextual regex into many parts",
			expr:      `($s := $pad("", 1000000, "a "); $count($split($s, /\ba/)))`,
			want:      "D2015",
			maxLength: 1 << 20, timeout: 30 * time.Second,
		},
		slow("formatNumber with a long decimal separator",
			`$length($formatNumber(1e300, "#,##0", {"decimal-separator": $pad("", 10000000, ".")}))`, "D2017"),
		{
			name: "keys of one large object many times",
			expr: `($o := $merge([1..100000].{$string($): 1}); $count($keys([1..100000].($o))))`,
			want: "D1012",
		},
		{name: "tuple stream with many bindings", expr: chainedTuples(1000000, 60), want: "D2015", timeout: 30 * time.Second},
		{
			name: "transform deleting every key of a large object",
			expr: `($o := [1..300000]{$string($): 1}; $count($keys($o ~> |$|{}, $keys($o)|)))`,
			// Long enough that building the object never reaches it, even
			// under the race detector, so the deletes decide the result.
			want: "D1012", timeout: 10 * time.Second,
		},
	}
}

// chainedTuples is a path that binds n numbers, then adds one focus
// variable per step for steps steps, so that each tuple of its stream holds
// steps+1 bindings while the stream stays n tuples long.
func chainedTuples(n, steps int) string {
	var b strings.Builder
	b.WriteString("($x := [1.." + strconv.Itoa(n) + "]; $count($x@$v")
	for i := range steps {
		b.WriteString(`.{"a": 1}@$v` + strconv.Itoa(i))
	}
	b.WriteString("))")
	return b.String()
}

func Test_hostileExpressions(t *testing.T) {
	if os.Getenv(hostileEnv) != "" {
		t.Skip("the child of this test runs Test_hostileChild only")
	}
	for i, tc := range hostileCases() {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^Test_hostileChild$", "-test.count=1", "-test.v")
			cmd.Env = append(os.Environ(), hostileEnv+"="+strconv.Itoa(i))
			out, err := cmd.CombinedOutput()
			text := string(out)
			if len(text) > 4000 {
				text = text[:4000] + "..."
			}
			require.NoError(t, err, "child failed:\n%s", text)
			_, got, ok := strings.Cut(text, "HOSTILE-RESULT ")
			require.True(t, ok, "child printed no result:\n%s", text)
			got, _, _ = strings.Cut(got, "\n")
			require.Equal(t, tc.want, got)
		})
	}
}

// Test_hostileChild runs one hostile case under a 128 MiB stack and a
// 1 GiB heap watchdog, and logs what it returned.
func Test_hostileChild(t *testing.T) {
	v := os.Getenv(hostileEnv)
	if v == "" {
		t.Skip("runs only as a child of Test_hostileExpressions")
	}
	i, err := strconv.Atoi(v)
	require.NoError(t, err)
	tc := hostileCases()[i]
	debug.SetMaxStack(128 << 20)
	go watchHeap()

	timeout := tc.timeout
	if timeout == 0 {
		timeout = 2 * time.Second
	}
	if tc.each != nil {
		for _, expr := range tc.each {
			e, cerr := Compile(expr, Options{Timeout: timeout})
			if cerr == nil {
				_, cerr = e.Evaluate(context.Background(), nil, nil)
			}
			var je *Error
			if cerr != nil && !errors.As(cerr, &je) {
				t.Logf("HOSTILE-RESULT %s: %v", expr, cerr)
				return
			}
		}
		t.Log("HOSTILE-RESULT ok")
		return
	}
	e, err := Compile(tc.expr, Options{Timeout: timeout, MaxLength: tc.maxLength})
	if tc.compile {
		t.Log("HOSTILE-RESULT " + errorCode(t, err))
		return
	}
	require.NoError(t, err)
	result, err := e.Evaluate(context.Background(), nil, nil)
	if err != nil {
		var je *Error
		require.ErrorAs(t, err, &je, "not a JSONata error: %v", err)
		require.LessOrEqual(t, len(je.Message), 3*maxMessageValue, "message is not bounded")
		t.Log("HOSTILE-RESULT " + je.Code)
		return
	}
	b, err := json.Marshal(ToGo(result))
	require.NoError(t, err)
	t.Log("HOSTILE-RESULT =" + string(b))
}

func errorCode(t *testing.T, err error) string {
	t.Helper()
	var je *Error
	require.ErrorAs(t, err, &je, "not a JSONata error: %v", err)
	return je.Code
}

// watchHeap crashes the process once the live heap passes
// hostileHeapLimit, which the parent reports as the case failing.
func watchHeap() {
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	for {
		metrics.Read(sample)
		if sample[0].Value.Uint64() > hostileHeapLimit {
			panic("live heap over 1 GiB")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Test_tupleStreamBudget shows a tuple stream whose tuples each hold many
// bindings: the fixed tupleWeight admits it under a MaxLength, though it
// allocates far more than that weight stands for, and the memory budget
// for the same MaxLength stops it.
func Test_tupleStreamBudget(t *testing.T) {
	const n, steps, maxLength = 200, 40, 1 << 16
	expr := chainedTuples(n, steps)
	evaluate := func(opts Options) (any, error) {
		e, err := Compile(expr, opts)
		require.NoError(t, err)
		return e.Evaluate(context.Background(), nil, nil)
	}

	// What the stream allocates with nothing in its way, against what the
	// fixed weight counts for its n tuples at each step.
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := evaluate(Options{})
	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	require.InDelta(t, float64(n), got, 0)
	allocated := int(after.TotalAlloc - before.TotalAlloc)
	counted := n * steps * tupleWeight * itemBytes
	t.Logf("allocated %d bytes, %.1f times what the fixed weight counts", allocated, float64(allocated)/float64(counted))
	require.Greater(t, allocated, 4*counted, "the fixed weight counts a tuple of many bindings for under a quarter of it")

	// The fixed weight admits the stream under maxLength, and the stream
	// allocates past the budget maxLength sets, which stops it.
	require.NoError(t, checkTuples(&evalState{maxLength: maxLength}, n))
	require.Greater(t, allocated, budgetFor(maxLength))
	_, err = evaluate(Options{MaxLength: maxLength})
	require.Equal(t, "D2015", errorCode(t, err))
	var je *Error
	require.ErrorAs(t, err, &je)
	require.Contains(t, je.Message, "memory budget")

	// The same stream with two steps fits the budget.
	e, err := Compile(chainedTuples(n, 2), Options{MaxLength: maxLength})
	require.NoError(t, err)
	got, err = e.Evaluate(context.Background(), nil, nil)
	require.NoError(t, err)
	require.InDelta(t, float64(n), got, 0)
}
