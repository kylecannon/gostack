package jsonata

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The tests in this file hold every loop over input-sized data to the time
// contract in the package docs: it ticks in proportion to its work, so that
// the timeout and the context are checked as it runs, not only before it.
// They decide that without a clock. A builtin or an operator runs on large
// input in a state that stops it with D1012 at its Nth look at the clock
// (evalState.stopAt), N the case's work over unitsPerCheck. A loop that
// ticks for each item looks once for every 256 items, so it reaches the Nth
// look long before it is done and ends in D1012; one that charges all its
// work in one count before it starts, or never ticks, looks once or not at
// all, and returns. The few builtins that charge one cheap pass up front are
// named in chargedOnce and held to the count alone: called in a state whose
// timeout has passed, each must end in D1012 with ticks for its input.

const (
	// loopItems is the length of a large array or object argument.
	loopItems = 1 << 14
	// loopBytes is the length of a large string argument: 16 MiB.
	loopBytes = 1 << 24
	// unitsPerCheck is the most work a loop may do for each look at the
	// clock: 1024 items, or 1024 units of 4 KiB of string. Ticking once
	// for each item looks every 256.
	unitsPerCheck = 1024
)

// stringUnits is the work units of a string of n bytes: one for each 4 KiB,
// the rate at which the string builtins tick.
func stringUnits(n int) int { return n >> 12 }

// loopCase is a builtin called on large arguments.
type loopCase struct {
	name string
	// args builds the arguments in st, which a regex matcher must belong to.
	args func(st *evalState) []any
	// units is the work the call must do: loopItems for a large array or
	// object, stringUnits for a large string.
	units int
}

// chargedOnce names the cases whose builtin charges its work in one count
// before a single pass of constant cost for each byte or item, a copy, a
// scan or a sum, and does not look at the clock during that pass.
var chargedOnce = map[string]bool{
	"append/generic":             true,
	"average/generic":            true,
	"base64decode/base64":        true,
	"base64encode/generic":       true,
	"boolean/falsy array":        true,
	"contains/string":            true,
	"decodeUrl/escapes":          true,
	"decodeUrlComponent/escapes": true,
	"encodeUrl/generic":          true,
	"encodeUrlComponent/generic": true,
	"eval/comment":               true,
	"eval/string":                true,
	"join/generic":               true,
	"length/generic":             true,
	"lowercase/generic":          true,
	"max/generic":                true,
	"min/generic":                true,
	"not/falsy array":            true,
	"pad/long string":            true,
	"replace/absent string":      true,
	"reverse/generic":            true,
	"shuffle/generic":            true,
	"split/absent string":        true,
	"split/string":               true,
	"substring/generic":          true,
	"substringAfter/generic":     true,
	"substringBefore/generic":    true,
	"sum/generic":                true,
	"uppercase/generic":          true,
	"operator/in":                true,
	"operator/array constructor": true,
	"operator/range":             true,
	"operator/concatenation":     true,
	"operator/string comparison": true,
	"operator/string equality":   true,
}

// knownUnticked names the cases that still fail the check: each fix
// removes its case, and the test fails while a named case passes.
var knownUnticked = map[string]bool{}

// constantTime names the builtins whose work does not grow with their
// input, with why.
var constantTime = map[string]string{
	"count":      "reads an array's length",
	"exists":     "compares with undefined",
	"type":       "reads a value's type",
	"error":      "raises an error",
	"assert":     "tests one value",
	"floor":      "one number",
	"ceil":       "one number",
	"round":      "one number",
	"abs":        "one number",
	"sqrt":       "one number",
	"power":      "one number",
	"random":     "no input",
	"millis":     "no input",
	"formatBase": "one number, at most 1076 digits in radix 2",
}

var (
	bigTextOnce sync.Once
	bigTextVal  string
)

// bigText is loopBytes of text with spaces, tabs, a newline and a
// two-byte character in every eleven bytes, and no '~' or '#'.
func bigText() string {
	bigTextOnce.Do(func() { bigTextVal = strings.Repeat("ab cd\té x\n", loopBytes/11) })
	return bigTextVal
}

// repeatTo is s repeated to at least loopBytes.
func repeatTo(s string) string { return strings.Repeat(s, loopBytes/len(s)+1) }

func numbers() *Array {
	a := &Array{Items: make([]any, loopItems)}
	for i := range a.Items {
		a.Items[i] = float64(i + 1)
	}
	return a
}

func falsy() *Array {
	a := &Array{Items: make([]any, loopItems)}
	for i := range a.Items {
		a.Items[i] = 0.0
	}
	return a
}

func strs() *Array {
	a := &Array{Items: make([]any, loopItems)}
	for i := range a.Items {
		a.Items[i] = "s" + strconv.Itoa(i)
	}
	return a
}

func objects() *Array {
	a := &Array{Items: make([]any, loopItems)}
	for i := range a.Items {
		o := NewObject()
		o.Set("a", float64(i))
		o.Set("k"+strconv.Itoa(i), true)
		a.Items[i] = o
	}
	return a
}

func bigObject() *Object {
	o := NewObject()
	for i := range loopItems {
		o.Set("k"+strconv.Itoa(i), float64(i))
	}
	return o
}

// callback is a function argument that does no work of its own, so that
// only the builtin's own loop can tick. It returns its first argument, or
// false when keep is false.
func callback(keep bool) *goFunc {
	return &goFunc{arity: 2, params: []string{"v", "i"}, fn: func(args []any) (any, error) {
		if !keep {
			return false, nil
		}
		return argAt(args, 0), nil
	}}
}

// regexArg is the matcher a regex literal evaluates to in st.
func regexArg(st *evalState, pattern string) any {
	return evaluateRegex(mustParse(pattern), st)
}

// genericArgs makes a builtin's arguments from its signature: the first
// string large and any after it "~", which bigText never holds; arrays,
// objects and any value large; numbers 1; functions a callback.
func genericArgs(sig *signature) ([]any, int) {
	var args []any
	units := 0
	bigString := false
	for _, p := range sig.params {
		typ := p.typ
		if strings.HasPrefix(typ, "(") {
			typ = typ[1:2]
		}
		switch typ {
		case "s":
			if bigString {
				args = append(args, "~")
				continue
			}
			bigString = true
			args = append(args, bigText())
			units = max(units, stringUnits(loopBytes))
		case "n":
			args = append(args, 1.0)
		case "b":
			args = append(args, true)
		case "f":
			args = append(args, callback(true))
		case "o":
			args = append(args, bigObject())
			units = max(units, loopItems)
		case "a":
			switch p.subtype {
			case "s":
				args = append(args, strs())
			case "o":
				args = append(args, objects())
			default:
				args = append(args, numbers())
			}
			units = max(units, loopItems)
		default:
			args = append(args, numbers())
			units = max(units, loopItems)
		}
	}
	return args, units
}

const (
	// copies is the length of an array of long strings, and copyBytes the
	// length of each: 1 MiB, 256 units, against one item.
	copies    = 1 << 8
	copyBytes = 1 << 20
)

// longCopies is one long string many times over.
func longCopies() *Array {
	a := &Array{Items: make([]any, copies)}
	s := strings.Repeat("a", copyBytes)
	for i := range a.Items {
		a.Items[i] = s
	}
	return a
}

func fixed(args ...any) func(*evalState) []any {
	return func(*evalState) []any { return args }
}

// loopOverrides are the builtins whose generic arguments do no large work,
// each with arguments that do.
func loopOverrides() map[string][]loopCase {
	text := stringUnits(loopBytes)
	return map[string][]loopCase{
		"string": {{name: "array", args: fixed(numbers()), units: loopItems}},
		"pad":    {{name: "long string", args: fixed(bigText(), 2.0), units: text}},
		"match": {{name: "regex", args: func(st *evalState) []any {
			return []any{bigText(), regexArg(st, `/x/`)}
		}, units: text}},
		"contains": {
			{name: "string", args: fixed(bigText(), "~"), units: text},
			{name: "regex", args: func(st *evalState) []any { return []any{bigText(), regexArg(st, `/~|#/`)} }, units: text},
		},
		"replace": {
			{name: "absent string", args: fixed(bigText(), "~", "_"), units: text},
			{name: "string", args: fixed(bigText(), " ", "_"), units: text},
			{name: "regex", args: func(st *evalState) []any {
				return []any{bigText(), regexArg(st, `/ /`), "_"}
			}, units: text},
		},
		"split": {
			{name: "absent string", args: fixed(bigText(), "~"), units: text},
			{name: "string", args: fixed(bigText(), " "), units: text},
			{name: "regex", args: func(st *evalState) []any { return []any{bigText(), regexArg(st, `/ /`)} }, units: text},
		},
		"distinct": {
			{name: "numbers", args: fixed(numbers()), units: loopItems},
			{name: "long duplicates", args: fixed(longCopies()), units: copies * stringUnits(copyBytes)},
		},
		"number":       {{name: "digits", args: fixed(repeatTo("1")), units: text}},
		"parseInteger": {{name: "words", args: fixed(repeatTo("one "), "w"), units: text}},
		"boolean":      {{name: "falsy array", args: fixed(falsy()), units: loopItems}},
		"not":          {{name: "falsy array", args: fixed(falsy()), units: loopItems}},
		"single":       {{name: "no match", args: fixed(numbers(), callback(false)), units: loopItems}},
		"keys":         {{name: "objects", args: fixed(objects()), units: loopItems}},
		"lookup":       {{name: "objects", args: fixed(objects(), "a"), units: loopItems}},
		"spread":       {{name: "objects", args: fixed(objects()), units: loopItems}},
		"sort": {
			{name: "numbers", args: fixed(numbers()), units: loopItems},
			{name: "comparator", args: fixed(numbers(), callback(true)), units: loopItems},
		},
		"base64decode":       {{name: "base64", args: fixed(repeatTo("QUJD")), units: text}},
		"decodeUrl":          {{name: "escapes", args: fixed(repeatTo("a%20")), units: text}},
		"decodeUrlComponent": {{name: "escapes", args: fixed(repeatTo("a%20")), units: text}},
		// One long token is a scan of its bytes, which $eval charges up
		// front; the parser ticks for each token and node it makes.
		"eval": {
			{name: "comment", args: fixed("/*" + bigText() + "*/1"), units: text},
			{name: "string", args: fixed(`"` + bigText() + `"`), units: text},
			{name: "array", args: fixed("false and [" + strings.Repeat("1,", loopBytes/2) + "1]"), units: text},
		},
		"toMillis": {
			{name: "iso fraction", args: fixed("2020." + repeatTo("1")), units: text},
			// A picture's parse is bounded by maxMatchSize positions.
			{name: "picture", args: fixed(strings.Repeat("1", maxMatchSize-2), "[Y]"), units: stringUnits(maxMatchSize)},
		},
		"fromMillis": {{name: "components", args: fixed(0.0, repeatTo("[Y]")), units: text}},
		"now":        {{name: "components", args: fixed(repeatTo("[Y]")), units: text}},
	}
}

// loopCases is every builtin's cases: its overrides, or one made from its
// signature.
func loopCases(t *testing.T) map[string][]loopCase {
	t.Helper()
	overrides := loopOverrides()
	out := map[string][]loopCase{}
	for name, fn := range builtins {
		if _, ok := constantTime[name]; ok {
			continue
		}
		if cs, ok := overrides[name]; ok {
			out[name] = cs
			continue
		}
		n, ok := fn.(*native)
		require.True(t, ok, name)
		args, units := genericArgs(n.sig)
		out[name] = []loopCase{{name: "generic", args: fixed(args...), units: units}}
	}
	return out
}

// loopState is a state that stops at its stopAt-th look at the clock, and
// whose timeout is an hour away; or, with stopAt zero, one whose timeout
// passed an hour before it was made. Both have a timeout, so that every
// search takes the path of an evaluation that can be stopped.
func loopState(stopAt int) *evalState {
	st := &evalState{
		maxDepth: DefaultMaxDepth, maxLength: DefaultMaxLength,
		timeout: time.Hour, start: time.Now(), stopAt: stopAt,
	}
	if stopAt == 0 {
		st.timeout, st.start = time.Nanosecond, time.Now().Add(-time.Hour)
	}
	st.timestamp = st.start
	return st
}

// callBuiltin calls a builtin's body in st, with no signature check, so that
// what ticks is the body alone.
func callBuiltin(st *evalState, fn *native, args []any) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			a, ok := r.(abort)
			if !ok {
				panic(r)
			}
			result, err = nil, a.err
		}
	}()
	env := newFrame(&frame{state: st, global: builtins})
	return fn.fn(&callCtx{env: env}, args)
}

// isTimeout reports whether err is D1012, also from inside $eval.
func isTimeout(err error) bool {
	var je *Error
	return errors.As(err, &je) && je.Code == "D1012"
}

// loopVerdict is what a builtin's case shows: "" when it ticks as its class
// must, or why not.
func loopVerdict(fn *native, once bool, c loopCase) string {
	return verdict(once, c.units, func(st *evalState) error {
		_, err := callBuiltin(st, fn, c.args(st))
		return err
	})
}

// verdict runs call, and is "" when it ticks in proportion to units of
// work, or says how it did not. A call that is not charged once must end in
// D1012 at its units/unitsPerCheck-th look at the clock. A charged-once
// call, in a state whose timeout has passed, must end in D1012 having
// counted at least a tick for every four units.
func verdict(once bool, units int, call func(st *evalState) error) string {
	if once {
		st := loopState(0)
		err := call(st)
		switch {
		case !isTimeout(err):
			return "ended without D1012 once the timeout had passed: " + errString(err)
		case st.ticks < units/4:
			return "ticked " + strconv.Itoa(st.ticks) + " times for " + strconv.Itoa(units) + " units of work"
		}
		return ""
	}
	want := max(1, units/unitsPerCheck)
	st := loopState(want)
	err := call(st)
	if !isTimeout(err) {
		return "looked at the clock " + strconv.Itoa(st.checks) + " times for " + strconv.Itoa(units) +
			" units of work, want " + strconv.Itoa(want) + ", and ended with " + errString(err)
	}
	return ""
}

func errString(err error) string {
	if err == nil {
		return "no error"
	}
	s := err.Error()
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

// Test_builtinLoopsTick runs every builtin in the function table on large
// arguments. Each must tick in proportion to its input, and end in D1012
// once the timeout has passed.
func Test_builtinLoopsTick(t *testing.T) {
	cases := loopCases(t)
	require.Len(t, builtins, len(cases)+len(constantTime), "every builtin is tested or named constant-time")
	require.Len(t, builtins, 65)
	names := make([]string, 0, len(cases))
	ids := map[string]bool{}
	for name, cs := range cases {
		names = append(names, name)
		for _, c := range cs {
			ids[name+"/"+c.name] = true
		}
	}
	for id := range chargedOnce {
		require.True(t, ids[id] || operatorIDs()[id], "chargedOnce names no case %s", id)
	}
	for id := range knownUnticked {
		require.True(t, ids[id] || operatorIDs()[id], "knownUnticked names no case %s", id)
	}
	slices.Sort(names)
	for _, name := range names {
		fn, _ := builtins[name].(*native)
		for _, c := range cases[name] {
			id := name + "/" + c.name
			t.Run(id, func(t *testing.T) {
				require.Positive(t, c.units, "the case does no large work")
				verdict := loopVerdict(fn, chargedOnce[id], c)
				if knownUnticked[id] {
					require.NotEmpty(t, verdict, "now ticks: remove it from knownUnticked")
					t.Skipf("known not to tick: %s", verdict)
				}
				require.Empty(t, verdict)
			})
		}
	}
}

// operatorCase is an operator or path stage over large input: expr, which
// runs it, against baseline, the same expression without it. What expr
// counts past what baseline counts is the stage's.
type operatorCase struct {
	name, expr, baseline string
	units                int
}

func operatorCases() []operatorCase {
	text := stringUnits(loopBytes)
	return []operatorCase{
		{name: "tuple index", expr: `($r := $x@$a#$i; 1)`, baseline: `($r := $x@$a; 1)`, units: loopItems},
		{name: "group by", expr: `($r := $x{$string($): $}; 1)`, baseline: `($r := $x; 1)`, units: loopItems},
		{
			name: "group by tuples", expr: `($r := $x@$a{$string($a): $a}; 1)`, baseline: `($r := $x@$a; 1)`,
			units: loopItems,
		},
		{name: "sort", expr: `($r := $x^($); 1)`, baseline: `($r := $x; 1)`, units: loopItems},
		{name: "sort strings descending", expr: `($r := $strs^(>$); 1)`, baseline: `($r := $strs; 1)`, units: loopItems},
		{name: "sort tuples", expr: `($r := $x@$a^($a); 1)`, baseline: `($r := $x@$a; 1)`, units: loopItems},
		{name: "wildcard object", expr: `($r := $o.*; 1)`, baseline: `($r := $o; 1)`, units: loopItems},
		{name: "wildcard array", expr: `($r := $objs.*; 1)`, baseline: `($r := $objs; 1)`, units: loopItems},
		{name: "descendants", expr: `($r := $objs.**; 1)`, baseline: `($r := $objs; 1)`, units: loopItems},
		{name: "filter", expr: `($r := $x[$ > 0]; 1)`, baseline: `($r := $x; 1)`, units: loopItems},
		{name: "name step", expr: `($r := $objs.a; 1)`, baseline: `($r := $objs; 1)`, units: loopItems},
		{name: "map step", expr: `($r := $x.($); 1)`, baseline: `($r := $x; 1)`, units: loopItems},
		{name: "equality", expr: `$objs = $objs2`, baseline: `($r := $objs; 1)`, units: loopItems},
		{name: "in", expr: `-1 in $x`, baseline: `($r := $x; 1)`, units: loopItems},
		{
			name: "in long strings", expr: `$long in $longs`, baseline: `($r := $longs; 1)`,
			units: copies * stringUnits(copyBytes),
		},
		{
			name: "template string", expr: `($r := $longs.(<<{$}>>); 1)`, baseline: `($r := $longs.($); 1)`,
			units: copies * stringUnits(copyBytes),
		},
		{
			name: "template text", expr: `($r := $longs.(<<` + strings.Repeat("a", copyBytes) + `>>); 1)`,
			baseline: `($r := $longs.($); 1)`, units: copies * stringUnits(copyBytes),
		},
		{name: "array constructor", expr: `($r := [$x, $x]; 1)`, baseline: `($r := $x; 1)`, units: loopItems},
		{name: "range", expr: `($r := [1..16384]; 1)`, baseline: `1`, units: loopItems},
		{name: "transform", expr: `($r := $objs ~> |$|{"b": 1}|; 1)`, baseline: `($r := $objs; 1)`, units: loopItems},
		{name: "result", expr: `$x`, baseline: `($r := $x; 1)`, units: loopItems},
		{name: "result of objects", expr: `$objs`, baseline: `($r := $objs; 1)`, units: loopItems},
		{name: "concatenation", expr: `($r := $s & $s; 1)`, baseline: `($r := $s; 1)`, units: text},
		{name: "concatenation of an array", expr: `($r := $x & ""; 1)`, baseline: `($r := $x; 1)`, units: loopItems},
		{name: "string comparison", expr: `$s < $t`, baseline: `($r := $s; 1)`, units: text},
		{name: "string equality", expr: `$s = $t`, baseline: `($r := $s; 1)`, units: text},
	}
}

func operatorIDs() map[string]bool {
	ids := map[string]bool{}
	for _, c := range operatorCases() {
		ids["operator/"+c.name] = true
	}
	for name := range stageCases() {
		ids["stage/"+name] = true
	}
	return ids
}

// stageCases are the path stages an expression cannot run apart from the
// steps around them, each called on its own on large input.
func stageCases() map[string]func(st *evalState) error {
	return map[string]func(st *evalState) error{
		// The index stage after a filter on a step that binds tuples, as in
		// $x@$a[true]#$i.
		"index": func(st *evalState) error {
			stream := &Array{sequence: true, tupleStream: true, Items: make([]any, loopItems)}
			for i := range stream.Items {
				stream.Items[i] = tuple{"@": float64(i)}
			}
			env := newFrame(&frame{state: st, global: builtins})
			_, err := evaluateStages([]*stage{{typ: "index", value: "$i"}}, stream, env)
			return err
		},
	}
}

// Test_stageLoopsTick holds the stages of stageCases to what the builtins
// are held to.
func Test_stageLoopsTick(t *testing.T) {
	for name, call := range stageCases() {
		id := "stage/" + name
		t.Run(name, func(t *testing.T) {
			v := verdict(chargedOnce[id], loopItems, call)
			if knownUnticked[id] {
				require.NotEmpty(t, v, "now ticks: remove it from knownUnticked")
				t.Skipf("known not to tick: %s", v)
			}
			require.Empty(t, v)
		})
	}
}

func operatorBindings() map[string]any {
	return map[string]any{
		"x": numbers(), "strs": strs(), "objs": objects(),
		"objs2": objects(), "o": bigObject(),
		// $long differs from every member of $longs in its last byte.
		"longs": longCopies(), "long": strings.Repeat("a", copyBytes-1) + "b",
		// $t is $s in a string of its own, so that comparing them reads both.
		"s": bigText(), "t": string([]byte(bigText())),
	}
}

// runOperator evaluates expr in st.
func runOperator(t *testing.T, st *evalState, expr string, bindings map[string]any) error {
	t.Helper()
	e, err := Compile(expr, Options{})
	require.NoError(t, err)
	_, err = e.runIn(st, nil, bindings)
	return err
}

// Test_operatorLoopsTick runs the operators and path stages that walk their
// input on large input. What each counts past its baseline must be as the
// builtins' is: D1012 at the units/unitsPerCheck-th look at the clock past
// the baseline's, or, for a stage charged once, a tick for every four
// units.
func Test_operatorLoopsTick(t *testing.T) {
	bindings := operatorBindings()
	for _, c := range operatorCases() {
		id := "operator/" + c.name
		t.Run(c.name, func(t *testing.T) {
			base := loopState(math.MaxInt)
			require.NoError(t, runOperator(t, base, c.baseline, bindings))
			var verdict string
			if chargedOnce[id] {
				st := loopState(math.MaxInt)
				require.NoError(t, runOperator(t, st, c.expr, bindings))
				if got := st.ticks - base.ticks; got < c.units/4 {
					verdict = "ticked " + strconv.Itoa(got) + " times for " + strconv.Itoa(c.units) + " units of work"
				}
			} else {
				want := max(1, c.units/unitsPerCheck)
				st := loopState(base.checks + want)
				err := runOperator(t, st, c.expr, bindings)
				if !isTimeout(err) {
					verdict = "looked at the clock " + strconv.Itoa(st.checks-base.checks) + " times past its baseline for " +
						strconv.Itoa(c.units) + " units of work, want " + strconv.Itoa(want) + ", and ended with " + errString(err)
				}
			}
			if knownUnticked[id] {
				require.NotEmpty(t, verdict, "now ticks: remove it from knownUnticked")
				t.Skipf("known not to tick: %s", verdict)
			}
			require.Empty(t, verdict)
		})
	}
}

// Test_indexKeysInDescendingOrder builds objects whose keys are array
// indices that each go in front of the ones before. An insert for each key
// moves every later one, over 100 GB of copying at this size with no tick,
// where one sort costs about what ascending keys do. Descending keys took
// more than 15 times as long as ascending ones with the inserts, so the bound
// is set by the ascending run on the same machine.
func Test_indexKeysInDescendingOrder(t *testing.T) {
	const n = 1 << 17
	// input is n numbers, and n objects of one key each, whose keys are
	// 0 to n-1 upwards or downwards.
	input := func(down bool) map[string]any {
		nums := &Array{Items: make([]any, n)}
		singles := &Array{Items: make([]any, n)}
		for i := range n {
			key := i
			if down {
				key = n - 1 - i
			}
			nums.Items[i] = float64(key)
			o := NewObject()
			o.Set(strconv.Itoa(key), true)
			singles.Items[i] = o
		}
		return map[string]any{"x": nums, "singles": singles}
	}
	up, down := input(false), input(true)
	for name, expr := range map[string]string{
		"group by": `$x{$string($): $}`,
		"merge":    `$merge($singles)`,
	} {
		t.Run(name, func(t *testing.T) {
			e, err := Compile(expr, Options{})
			require.NoError(t, err)
			start := time.Now()
			_, err = e.Evaluate(t.Context(), nil, up)
			require.NoError(t, err)
			ascending := time.Since(start)

			start = time.Now()
			v, err := e.Evaluate(t.Context(), nil, down)
			require.NoError(t, err)
			require.Less(t, time.Since(start), 5*ascending+time.Second)

			o, ok := v.(*Object)
			require.True(t, ok)
			require.Equal(t, n, o.Len())
			for i, k := range o.Keys() {
				if k != strconv.Itoa(i) {
					t.Fatalf("key %d is %s", i, k)
				}
			}
		})
	}
}

// Test_orderedObject holds the one sort to the order Set keeps.
func Test_orderedObject(t *testing.T) {
	for _, keys := range [][]string{
		nil,
		{"b", "a"},
		{"3", "1", "2"},
		{"b", "10", "a", "9", "01", "4294967295", "4294967294", "", "-1", "0"},
	} {
		want := NewObject()
		vals := map[string]any{}
		for i, k := range keys {
			want.Set(k, float64(i))
			vals[k] = float64(i)
		}
		got := orderedObject(nil, keys, vals)
		require.Equal(t, append([]string{}, want.keys...), append([]string{}, got.keys...))
		require.Equal(t, want.vals, got.vals)
		require.Equal(t, want.indexes, got.indexes)

		// A key set later still lands in its place.
		want.Set("5", true)
		got.Set("5", true)
		require.Equal(t, want.keys, got.keys)
	}
}
