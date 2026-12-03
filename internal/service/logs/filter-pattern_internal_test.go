package logs

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The messages of LocalStack's TestFilterLogEventsPatterns.
var patternMessages = []string{
	"hello", "world", "hello world", "goodbye world", "hello cruela", "goodbye cruel world",
	`{"message":"hello","level":"ERROR","latency":250,"user":{"id":"u1"}}`,
	`{"message":"bye","level":"INFO","latency":40}`,
	// The level is ERROR, its R written as an escape.
	`{"level":"E\u0052ROR","latency":1}`,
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
		{`{ $.user = * }`, []string{jsonHello}},
		{`{ $.level = "INFO" || $.latency >= 250 }`, []string{jsonHello, jsonBye}},
		{`{ $.level = "INFO" && $.latency > 100 }`, nil},
		// Outside the subset: every event, as LocalStack Community answers.
		{"[ip, user]", patternMessages},
		{`{ $.a = }`, patternMessages},
		{`"open`, patternMessages},
		{`{ $.level > "x" }`, patternMessages},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			match := compilePattern(tc.pattern)

			var got []string

			for _, m := range patternMessages {
				if match(m) {
					got = append(got, m)
				}
			}

			require.Equal(t, tc.want, got)
		})
	}
}

// FuzzCompilePattern holds that no pattern panics, and that a pattern of bare
// words matches a message that holds the pattern itself.
func FuzzCompilePattern(f *testing.F) {
	for _, seed := range []string{"", "hello", `"a b" ?c -d`, `{ $.a.b = "x" && $.n > 1 || $.c = * }`, "[a, b]", `{`} {
		f.Add(seed, "hello a b c")
	}

	f.Fuzz(func(t *testing.T, pattern, message string) {
		match := compilePattern(pattern)
		match(message)

		trimmed := strings.TrimSpace(pattern)
		if strings.Contains(pattern, `"`) || strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
			return
		}

		terms, _ := splitTerms(pattern)
		for _, term := range terms {
			if len(term) > 1 && (term[0] == '?' || term[0] == '-') {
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
