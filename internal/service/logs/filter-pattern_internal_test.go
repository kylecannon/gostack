package logs

import (
	"context"
	"regexp/syntax"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The messages of LocalStack's TestFilterLogEventsPatterns.
var patternMessages = []string{
	"hello", "world", "hello world", "goodbye world", "hello cruela", "goodbye cruel world",
	`{"message":"hello","level":"ERROR","latency":250,"user":{"id":"u1"}}`,
	`{"message":"bye","level":"INFO","latency":40}`,
	// The level is ERROR with no message.
	`{"level":"ERROR","latency":1}`,
}

// matching returns the messages match accepts.
func matching(match matcher, messages []string) []string {
	var got []string

	for _, m := range messages {
		if match(m) {
			got = append(got, m)
		}
	}

	return got
}

func Test_compilePattern(t *testing.T) {
	hello, world, helloWorld := patternMessages[0], patternMessages[1], patternMessages[2]
	goodbye, helloCruela, goodbyeCruel := patternMessages[3], patternMessages[4], patternMessages[5]
	jsonHello, jsonBye, jsonEscaped := patternMessages[6], patternMessages[7], patternMessages[8]

	for _, tc := range []struct {
		pattern string
		want    []string
	}{
		{"", patternMessages},
		{"   ", patternMessages},
		{hello, []string{hello, helloWorld, helloCruela, jsonHello}},
		{goodbye, []string{goodbye, goodbyeCruel}},
		{`"hello cruel"`, []string{helloCruela}},
		{"?cruel ?bye", []string{goodbye, helloCruela, goodbyeCruel, jsonBye}},
		{"world -goodbye", []string{world, helloWorld}},
		{"Hello", nil},
		{`{$.message = "hello"}`, []string{jsonHello}},
		{`{ $.message != "hello" }`, []string{jsonBye}},
		{`{ $.level = ERROR }`, []string{jsonHello, jsonEscaped}},
		{`{ $.latency > 100 }`, []string{jsonHello}},
		{`{ $.latency <= 40 }`, []string{jsonBye, jsonEscaped}},
		{`{ $.user.id = "u1" }`, []string{jsonHello}},
		{`{ $.message = * }`, []string{jsonHello, jsonBye}},
		{`{ $.level = "INFO" || $.latency >= 250 }`, []string{jsonHello, jsonBye}},
		{`{ $.level = "INFO" && $.latency > 100 }`, nil},
		// A selector that points to an object matches with no op.
		{`{ $.user = * }`, nil},
		{`{ $.user != "x" }`, nil},
		// Outside the syntax: every event, as LocalStack Community answers.
		{"[ip, user]", patternMessages},
		{`{ $.a = }`, patternMessages},
		{`"open`, patternMessages},
		{`{ $.level > "x" }`, patternMessages},
		{`{ $.a = 1 `, patternMessages},
		{`{ ($.a = 1 }`, patternMessages},
		{`%(unclosed%`, patternMessages},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			require.Equal(t, tc.want, matching(compilePattern(tc.pattern), patternMessages))
		})
	}
}

// The log events of the user guide's "Filter pattern syntax" page.
var (
	guideMessages = []string{
		"[ERROR 400] BAD REQUEST", "[ERROR 401] UNAUTHORIZED REQUEST", "[ERROR 419] MISSING ARGUMENTS",
		"[ERROR 420] INVALID ARGUMENTS", "[INFO] REQUEST FAILED", "[WARN] UNAUTHORIZED REQUEST",
		"[ERROR 500] INTERNAL SERVER ERROR", "[SUCCESS 200] AUTHORIZED REQUEST", "offset -1 applied",
	}
	guideEvent = `{"eventType":"UpdateTrail","sourceIPAddress":"111.111.111.111","arrayKey":["value",` +
		`"another value"],"objectList":[{"name":"a","id":1},{"name":"b","id":2}],"SomeObject":null,` +
		`"cluster.name":"c","enabled":true,"number":[1000]}`
	guideCompound = `{"user":{"id":1,"email":"John.Stiles@example.com"},"users":[{"id":2,` +
		`"email":"John.Doe@example.com"},{"id":3,"email":"Jane.Doe@example.com"}],` +
		`"actions":["GET","PUT","DELETE"],"coordinates":[[0,1,2],[4,5,6],[7,8,9]]}`
)

// Test_compilePatternGuide checks the examples of the user guide's "Filter
// pattern syntax" page against the events it gives for them.
func Test_compilePatternGuide(t *testing.T) {
	m := guideMessages

	for _, tc := range []struct {
		pattern string
		want    []string
	}{
		{"ERROR", []string{m[0], m[1], m[2], m[3], m[6]}},
		{"ERROR ARGUMENTS", []string{m[2], m[3]}},
		{"?ERROR ?ARGUMENTS", []string{m[0], m[1], m[2], m[3], m[6]}},
		// ? terms are ignored next to a term without one.
		{"?ERROR ?ARGUMENTS REQUEST", []string{m[0], m[1], m[4], m[5], m[7]}},
		{"?ERROR -REQUEST", []string{m[2], m[3], m[6], m[8]}},
		{`"INTERNAL SERVER ERROR"`, []string{m[6]}},
		{"ERROR -ARGUMENTS", []string{m[0], m[1], m[6]}},
		{`" "`, m},
		{`""`, m},
		{"%AUTHORIZED%", []string{m[1], m[5], m[7]}},
		{`%^\[ERROR 4[0-9]{2}\]%`, []string{m[0], m[1], m[2], m[3]}},
		{"%ERROR% -%ARGUMENTS$%", []string{m[0], m[1], m[6]}},
		// A quoted term is text: "-1" is no exclusion.
		{`"-1"`, []string{m[8]}},
		{`"?ERROR"`, nil},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			require.Equal(t, tc.want, matching(compilePattern(tc.pattern), m))
		})
	}
}

// Test_compileJSONPatternGuide checks the JSON examples of the user guide's
// "Filter pattern syntax" page, and the edges of the number and selector
// syntax.
func Test_compileJSONPatternGuide(t *testing.T) {
	for _, tc := range []struct {
		pattern, message string
		want             bool
	}{
		{`{ $.eventType = "UpdateTrail" }`, guideEvent, true},
		{`{ $.sourceIPAddress != 123.123.* }`, guideEvent, true},
		{`{ $.sourceIPAddress != 111.111.* }`, guideEvent, false},
		{`{ $.arrayKey[0] = "value" }`, guideEvent, true},
		{`{ $.arrayKey[1] = "value" }`, guideEvent, false},
		{`{ $.arrayKey[9] != "value" }`, guideEvent, false},
		{`{ $.eventType = %Trail% }`, guideEvent, true},
		{`{ $.eventType != %^Trail% }`, guideEvent, true},
		{`{ $.arrayKey[*] = %val.{2}% }`, guideEvent, true},
		{`{ $.* = %111\.111\.111\.1[0-9]{1,2}% }`, guideEvent, true},
		{`{ $.['cluster.name'] = "c" }`, guideEvent, true},
		{`{ $.SomeObject IS NULL }`, guideEvent, true},
		{`{ $.eventType IS NULL }`, guideEvent, false},
		{`{ $.enabled IS TRUE }`, guideEvent, true},
		{`{ $.enabled IS FALSE }`, guideEvent, false},
		{`{ $.SomeOtherObject NOT EXISTS }`, guideEvent, true},
		{`{ $.SomeObject NOT EXISTS }`, guideEvent, false},
		{`{ $.eventType = "Update*" }`, guideEvent, true},
		{`{ $.eventType = Update* }`, guideEvent, true},
		{`{ $.eventType = "Update" }`, guideEvent, false},
		{`{ $.objectList[1].id = 2 }`, guideEvent, true},
		{`{ $.objectList[*].name = "b" }`, guideEvent, true},
		{`{ $.number[0] = 1e+3 }`, guideEvent, true},
		{`{ $.number[0] != 1e-3 }`, guideEvent, true},
		{`{ $.number[0] = 1* }`, guideEvent, true},
		// A selector that points to an array or an object never matches,
		// whatever the operator.
		{`{ $.arrayKey = "value" }`, guideEvent, false},
		{`{ $.objectList != "x" }`, guideEvent, false},
		{`{ $.objectList[0] != 1 }`, guideEvent, false},
		{`{ ($.user.id = 1) && ($.users[0].email = "John.Doe@example.com") }`, guideCompound, true},
		{
			`{ $.user.email = "John.Stiles@example.com" || $.coordinates[0][1] = "nonmatch" && ` +
				`$.actions[2] = "nonmatch" }`, guideCompound, true,
		},
		{
			`{ ($.user.email = "John.Stiles@example.com" || $.coordinates[0][1] = "nonmatch") && ` +
				`$.actions[2] = "nonmatch" }`, guideCompound, false,
		},
		{`{ ($.user.id = 2 && $.users[0].email = "nonmatch") || $.actions[2] = "GET" }`, guideCompound, false},
		{`{ $.coordinates[2][0] >= 7 }`, guideCompound, true},
		// Inf, NaN and 0x10 are no numbers: they are strings.
		{`{ $.v = Inf }`, `{"v":"Inf"}`, true},
		{`{ $.v = NaN }`, `{"v":"NaN"}`, true},
		{`{ $.v = 0x10 }`, `{"v":16}`, false},
		{`{ $.v = 0x10 }`, `{"v":"0x10"}`, true},
		{`{ $.v = -2.5e1 }`, `{"v":-25}`, true},
		{`{ $.v = .5 }`, `{"v":0.5}`, true},
		// A string compares with strings, a number with numbers.
		{`{ $.v = "16" }`, `{"v":16}`, false},
		{`{ $.v != 16 }`, `{"v":"16"}`, true},
		{`{ $.v = 1 }`, `not json`, false},
		// A value the encoder escaped matches its text.
		{`{ $.m = "a<b" }`, `{"m":"a\u003cb"}`, true},
		{`{ $.p = "a/b" }`, `{"p":"a\/b"}`, true},
		{`{ $.u = "café" }`, `{"u":"caf\u00e9"}`, true},
		{`{ $.u = "cafe" }`, `{"u":"\u0063afe"}`, true},
	} {
		t.Run(tc.pattern+" "+tc.message, func(t *testing.T) {
			require.Equal(t, tc.want, compilePattern(tc.pattern)(tc.message))
		})
	}
}

// FuzzCompilePattern holds that no pattern panics, and that a pattern of bare
// words matches a message that holds the pattern itself.
func FuzzCompilePattern(f *testing.F) {
	for _, seed := range []string{
		"", "hello", `"a b" ?c -d`, `{ $.a.b = "x" && $.n > 1 || $.c = * }`, "[a, b]", `{`,
		`{ ($.a[0] = %x% || $.['b.c'] IS NULL) && $.* NOT EXISTS }`, "%a|b%",
	} {
		f.Add(seed, "hello a b c")
	}

	f.Fuzz(func(t *testing.T, pattern, message string) {
		match := compilePattern(pattern)
		match(message)

		trimmed := strings.TrimSpace(pattern)
		if strings.ContainsAny(pattern, `"%`) || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			return
		}

		terms, _ := splitTerms(trimmed)
		for _, term := range terms {
			if term.op != 0 {
				return
			}
		}

		require.True(t, match(message+pattern), "%q must match a message that holds it", pattern)
	})
}

// Test_streamInsert stores batches out of order and checks the stream stays
// in (Timestamp, Seq) order with every event.
func Test_streamInsert(t *testing.T) {
	var (
		s   stream
		seq uint64
	)

	put := func(timestamps ...int64) {
		batch := make([]event, len(timestamps))
		for i, ts := range timestamps {
			batch[i] = event{Timestamp: ts, Seq: seq}
			seq++
		}

		s.insert(batch)
	}

	put(10, 20, 30)
	put(5, 20, 40)
	put(1)
	put(30, 30)
	put(50)

	got := make([][2]int64, len(s.events))
	for i, e := range s.events {
		got[i] = [2]int64{e.Timestamp, int64(e.Seq)}
	}

	require.Equal(t, [][2]int64{
		{1, 6}, {5, 3}, {10, 0}, {20, 1}, {20, 4}, {30, 2}, {30, 7}, {30, 8}, {40, 5}, {50, 9},
	}, got)

	lo, hi := s.window(new(int64(20)), new(int64(40)))
	require.Equal(t, [2]int{3, 8}, [2]int{lo, hi})
}

// Test_regexProgramIsBounded checks a regular expression that compiles to a
// program past maxPatternInst is refused before its matcher is built, in each place a
// pattern takes one, so the pattern matches every event as an unreadable one
// does, at once; a small one still filters.
func Test_regexProgramIsBounded(t *testing.T) {
	t.Parallel()

	// 1,011 characters, under the 1,024 the API allows: about a million
	// instructions once the repeat expands.
	huge := "(" + strings.Repeat(".?", 500) + "){1000}#"
	message := strings.Repeat("a", 1000)

	for _, pattern := range []string{"%" + huge + "%", "x %" + huge + "%", `{ $.a = %` + huge + `% }`} {
		start := time.Now()
		match := compilePattern(pattern)
		require.True(t, match(message), pattern[:12])
		require.Less(t, time.Since(start), 3*time.Second, pattern[:12])
	}

	match := compilePattern(`%ERR(OR)?\s[0-9]{3}%`)
	require.True(t, match("ERROR 500"))
	require.False(t, match("ERROR five"))
}

// Test_mergeStopsForAGoneCaller checks the merge returns the context's error
// once the request's context is done, not the events.
func Test_mergeStopsForAGoneCaller(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	events := make([]event, 1000)
	for i := range events {
		events[i] = event{Timestamp: int64(i), Seq: uint64(i), Message: "m"}
	}

	out, err := mergeSources(ctx, []source{{name: "s", events: events}}, matchAll, 10)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, out)

	out, err = mergeSources(t.Context(), []source{{name: "s", events: events}}, matchAll, 10)
	require.NoError(t, err)
	require.Len(t, out.Events, 10)
}

// Test_regexBudgetIsPatternWide checks the instructions are counted across
// all the regular expressions of one pattern: two that fit alone but not
// together refuse the pattern, so it matches every event, while two small
// ones still filter. The budget's edge is exact.
func Test_regexBudgetIsPatternWide(t *testing.T) {
	t.Parallel()

	// Each about 403 instructions: one fits, two do not.
	half := `%(?:.?){200}#%`
	b := regexBudget(maxPatternInst)
	_, ok := b.compile(half[1 : len(half)-1])
	require.True(t, ok)

	message := strings.Repeat("a", 1000)
	patterns := []string{
		"?" + half + " ?" + half,
		half + " " + half,
		`{ $.a = ` + half + ` || $.b = ` + half + ` }`,
	}
	for _, pattern := range patterns {
		require.True(t, compilePattern(pattern)(message), pattern)
	}

	match := compilePattern(`?%ERR(OR)?% ?%WARN(ING)?%`)
	require.True(t, match("a WARNING"))
	require.False(t, match("all fine"))

	edge, err := syntax.Parse(`a{1,10}`, syntax.Perl)
	require.NoError(t, err)
	prog, err := syntax.Compile(edge.Simplify())
	require.NoError(t, err)

	exact := regexBudget(len(prog.Inst))
	_, ok = exact.compile(`a{1,10}`)
	require.True(t, ok)
	require.Zero(t, exact)

	short := regexBudget(len(prog.Inst) - 1)
	_, ok = short.compile(`a{1,10}`)
	require.False(t, ok)
}

// Test_mergeLooksAtTheContextWhileScanning checks a request whose context
// ends partway through the scan stops there, for small events and for large
// ones.
func Test_mergeLooksAtTheContextWhileScanning(t *testing.T) {
	t.Parallel()

	for _, size := range []int{1, ctxCheckBytes} {
		events := make([]event, 1000)
		for i := range events {
			events[i] = event{Timestamp: int64(i), Seq: uint64(i), Message: strings.Repeat("m", size)}
		}

		ctx, cancel := context.WithCancel(t.Context())
		seen := 0
		match := func(string) bool {
			if seen++; seen == 300 {
				cancel()
			}

			return false
		}

		_, err := mergeSources(ctx, []source{{name: "s", events: events}}, match, 10)
		require.ErrorIs(t, err, context.Canceled)
		require.Less(t, seen, 300+ctxCheckBytes/ctxEventBytes+1, size)

		cancel()
	}
}
