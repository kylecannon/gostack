package jsonata

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
	// timeout is Options.Timeout; zero is 2s, and noTimeout none. Cases
	// that must finish with a result get longer, since the race detector
	// slows them several times. A case that must fail D2015 or D2017 runs
	// with none, so that a slow machine cannot turn it into D1012.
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

// noTimeout is a hostileCase timeout that runs the case with no
// Options.Timeout: the parent's two-minute kill is its only clock.
const noTimeout = -1

// sized is a case that must fail with a size code, D2015 or D2017, run
// with no timeout.
func sized(name, expr, want string) hostileCase {
	return hostileCase{name: name, expr: expr, want: want, timeout: noTimeout}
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
		sized("reduce doubling a string", `$reduce([1..64], function($acc, $v){ $acc & $acc }, "x")`, "D2017"),
		sized("reduce doubling with join", `$reduce([1..64], function($acc, $v){ $join([$acc, $acc]) }, "x")`, "D2017"),
		sized("reduce doubling with append",
			`$count($reduce([1..64], function($acc, $v){ $append($acc, $acc) }, [1]))`, "D2015"),
		sized("string of a shared value", "$string("+dag+")", "D2017"),
		sized("result of a shared value", dag, "D2015"),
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
		sized("tuple steps past the length limit", `($x := [1..3000]; $count($x@$a.$x@$b))`, "D2015"),
		sized("index steps past the length limit", `($x := [1..3000]; $count($x#$i.$x#$j))`, "D2015"),
		sized("index of a long array", `($x := [1..2000000]; $count($x#$i))`, "D2015"),
		sized("index of a long sorted array", `($x := [1..1100000]; $count($x^($)#$i))`, "D2015"),
		{name: "boolean of a shared array", expr: "(" + sharedArray("[0]") + ") ? 1 : 0", want: "=0"},
		{name: "keys of a shared array", expr: "$keys(" + sharedArray(`[{"k": 1}]`) + ")", want: `="k"`},
		slow("boolean of a deep array", `$boolean($reduce([1..1000000], function($a, $v){ [[$a]] }, [0]))`, "D1011"),
		slow("keys of a deep array", `$keys($reduce([1..1000000], function($a, $v){ [[$a]] }, [{"k": 1}]))`, "D1011"),
		sized("split into characters past the length limit",
			`($s := $pad("", 10000000, "a"); $count($split($s & $s & $s & $s & $s & $s, "")))`, "D2015"),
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
		sized("lookup of one large array many times",
			`($o := {"a": [1..10000000]}; $count($lookup([1..1000].($o), "a")))`, "D2015"),
		// Each separator copies the digits before it: quadratic, so the
		// timeout ends it.
		{
			name: "fromMillis with many fractional-second separators",
			expr: `$length($fromMillis(0, "[f" & $pad("", 1000000, "x") & "0]"))`, want: "D1012",
		},
		sized("fromMillis with many components",
			`($p := $pad("", 9999999, "[Y]"); $length($fromMillis(0, $p & $p)))`, "D2015"),
		{
			name:      "split on a contextual regex into many parts",
			expr:      `($s := $pad("", 2200000, "a "); $count($split($s, /\ba/)))`,
			want:      "D2015",
			maxLength: 1 << 20, timeout: noTimeout,
		},
		// Every step copies the ten-million-character separator, so the
		// timeout ends it.
		{
			name: "formatNumber with a long decimal separator",
			expr: `$length($formatNumber(1e300, "#,##0", {"decimal-separator": $pad("", 10000000, ".")}))`,
			want: "D1012", timeout: 500 * time.Millisecond,
		},
		{
			name: "keys of one large object many times",
			expr: `($o := $merge([1..100000].{$string($): 1}); $count($keys([1..100000].($o))))`,
			want: "D1012",
		},
		{name: "tuple stream with many bindings", expr: chainedTuples(1000000, 60), want: "D2015", timeout: noTimeout},
		// Go's regexp runs on without a check, for the string's length
		// times the size of the pattern's program.
		{name: "wide regex over a long string", expr: `$contains($pad("", 10000000, "a"), /a.{1000}b/)`, want: "D1012"},
		// The function made on each iteration is called once, and nothing
		// keeps it after.
		{
			name: "function made and called on each of many iterations",
			expr: `$sum([1..9000000].(function($x){ $x }($)))`, want: "=40500004500000", timeout: noTimeout,
		},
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
	switch timeout {
	case 0:
		timeout = 2 * time.Second
	case noTimeout:
		timeout = 0
	default:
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

// Test_hostileSizeCasesHaveNoTimeout holds every case that must fail with a
// size code to no timeout: under one, a slow machine fails it D1012.
func Test_hostileSizeCasesHaveNoTimeout(t *testing.T) {
	for _, tc := range hostileCases() {
		if tc.want == "D2015" || tc.want == "D2017" {
			require.Equal(t, time.Duration(noTimeout), tc.timeout, tc.name)
		}
	}
}

// Test_boundsKeepOrdinaryResults evaluates, at the default Options, ordinary
// expressions that build many values one after another: each value stays
// within MaxLength, so each returns what it returns with no bounds at all.
func Test_boundsKeepOrdinaryResults(t *testing.T) {
	cases := []struct {
		expr      string
		maxLength int
		want      float64
	}{
		{expr: `($d := {"items": [1..4000].{"price": $}}; $count($d.items.($sum($d.items.price))))`, want: 4000},
		{expr: `$count($reduce([1..10000], function($a, $v){ $append($a, $v) }, []))`, want: 10000},
		{expr: `$length($reduce([1..50000], function($a, $v){ $a & "x" }, ""))`, want: 50000},
		{
			expr: `$count($keys($reduce([1..3500], function($a, $v){ $merge([$a, {$string($v): $v}]) }, {})))`,
			want: 3500,
		},
		{expr: `$count($match($pad("", 900000, "a "), /a/))`, want: 450000},
		{expr: `($s := "é" & $pad("", 12000, "a"); $count([0..11999].$substring($s, $, 1)))`, want: 12000},
		{expr: `$count([1..100].{"a": $})`, maxLength: 1000, want: 100},
		// Joins up to the top of the tuple stream's bound, 16Mi values at
		// 16 for each tuple.
		{expr: `($x := [1..800]; $count($x@$a.$x@$b))`, want: 640000},
		{expr: `($x := [1..1024]; $count($x@$a.$x@$b))`, want: 1048576},
		{expr: `($x := [1..101]; $count($x@$a.$x@$b.$x@$c))`, want: 1030301},
		{expr: `($x := [1..524288]; $y := [1, 2]; $count($x@$a.$y@$b))`, want: 1048576},
		{expr: `$length($fromMillis(0))`, maxLength: 100, want: 24},
		{expr: `$length($fromMillis(0, "[Y0001]-[M01]-[D01]T[H01]:[m01]:[s01]"))`, maxLength: 100, want: 19},
	}
	for _, tc := range cases {
		t.Run(tc.expr, func(t *testing.T) {
			e, err := Compile(tc.expr, Options{MaxLength: tc.maxLength})
			require.NoError(t, err)
			got, err := e.Evaluate(context.Background(), nil, nil)
			require.NoError(t, err)
			require.InDelta(t, tc.want, got, 0)
		})
	}
}

// Test_regexReaderMatchesString searches long text from many offsets
// twice: in an evaluation with a timeout, which reads the text through a
// tickingReader, and in one without, which searches the string. Both must
// find the same match, and a pattern that depends on the text before the
// offset the match the whole string's search finds first at or past it.
func Test_regexReaderMatchesString(t *testing.T) {
	text := strings.Repeat("ab cd\né x ", 100000)
	patterns := []struct{ pattern, flags string }{
		{pattern: `c`},
		{pattern: `(x) (a)b`},
		{pattern: `é|zz`},
		{pattern: `zz`},
		{pattern: `\bc`},
		{pattern: `\Bb`},
		{pattern: `^é`, flags: "m"},
		{pattern: `(d)$`, flags: "m"},
		// Literal prefixes: the reader search skips to those of the patterns with
		// no context assertion (é x (a), qq(x)), and not to cd\b or x\B.
		{pattern: `é x (a)`},
		{pattern: `cd\b`},
		{pattern: `x\B`},
		{pattern: `qq(x)`},
		{pattern: `AB C`, flags: "i"},
		// One-pass anchored patterns, whose literal prefix follows a ^
		// that a skip to it would satisfy.
		{pattern: `^cd`},
		{pattern: `^é`},
		{pattern: `^cd$`},
		{pattern: `^ab cd`},
	}
	ticking := &evalState{timeout: time.Hour, start: time.Now()}
	plain := &evalState{}
	u, err := newU16(nil, text)
	require.NoError(t, err)
	for _, p := range patterns {
		re, cerr := compileJSRegex(p.pattern, p.flags)
		require.Nil(t, cerr)
		var all [][]int
		if re.contextual {
			all = re.re.FindAllStringSubmatchIndex(text, -1)
		}
		for _, from := range []int{0, 1, 2, 3, 5, 6, 8, 9, 10, 11, 12345, 300001} {
			require.True(t, utf8.RuneStart(text[from]))
			require.Greater(t, len(text)-from, longSearch/re.programInsts(), "the timed search reads through the reader")
			viaReader, err := (&regexSearch{re: re, st: ticking, str: text, u: u}).exec(from)
			require.NoError(t, err)
			viaString, err := (&regexSearch{re: re, st: plain, str: text, u: u}).exec(from)
			require.NoError(t, err)
			require.Equal(t, viaString, viaReader, "%s from %d", p.pattern, from)
			if re.contextual {
				var want []int
				for _, loc := range all {
					if loc[0] >= from {
						want = loc
						break
					}
				}
				require.Equal(t, want, viaString, "%s from %d", p.pattern, from)
			}
		}
	}
}

// Test_regexBenchmarkPaths holds BenchmarkRegexSearch's subjects to the
// paths its comment names: each pattern's first subject searched as a
// string, its second through the reader.
func Test_regexBenchmarkPaths(t *testing.T) {
	for _, p := range regexPatterns {
		re, cerr := compileJSRegex(p.pattern, "")
		require.Nil(t, cerr)
		require.Len(t, p.subjects, 2, p.name)
		require.LessOrEqual(t, len(regexSubject(p.subjects[0])), longSearch/re.programInsts(), p.name)
		require.Greater(t, len(regexSubject(p.subjects[1])), longSearch/re.programInsts(), p.name)
	}
}
