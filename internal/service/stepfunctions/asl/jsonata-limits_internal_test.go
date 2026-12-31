package asl

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	// overCap is an expression whose result refers five times to one string of
	// a million bytes: the engine holds it once, and written out it is just
	// over maxResultBytes.
	overCap   = `($s := $pad('', 1000000); [$s,$s,$s,$s,$s])`
	overLimit = threw + "Expression evaluation memory limit exceeded"
	// fullVariable is how long a string is whose JSON text is as large as one
	// variable may be.
	fullVariable = 256*1024 - 2
	fieldAssignA = "Assign/a"
)

// requireSmallHistory checks that nothing of a value over the cap was written
// to the history of x.
func requireSmallHistory(t *testing.T, x *Execution) {
	t.Helper()

	text, err := json.Marshal(x.History())
	require.NoError(t, err)
	require.Less(t, len(text), 100_000)
}

func Test_JSONata_resultSize(t *testing.T) {
	const (
		text = `$pad('', 1000000)`
		keys = `($k := $pad('', 1000000); $merge([1..5].{$k & $string($): 1}))`
		// The engine itself holds one result to 1,048,576 values.
		smallItems = `[1..900000]`
	)

	marked := func(expr string) string { return `"{% ` + expr + ` %}"` }

	tests := []struct {
		name         string
		give         string
		wantExpr     string
		wantLocation string
	}{
		{"one string many times", passOutput(marked(overCap)), overCap, fieldOutput},
		{"object keys", passOutput(marked(keys)), keys, fieldOutput},
		{
			"many small values",
			passOutput(`[` + strings.Repeat(marked(smallItems)+`,`, 2) + marked(smallItems) + `]`),
			smallItems, fieldOutput + "[2]",
		},
		{
			"the expressions of one field together",
			passOutput(`[{"a":` + marked(text) + `},` + strings.Repeat(marked(text)+`,`, 3) + marked(text) + `]`),
			text, fieldOutput + "[4]",
		},
		{
			fieldAssign, queryState(`"Type":"Pass","Output":1,"Assign":{"a":` + marked(overCap) + `}`), overCap,
			fieldAssignA,
		},
		{fieldArguments, taskState(`"Arguments":{"a":` + marked(overCap) + `},"Output":1`), overCap, "Arguments/a"},
		{
			"an ItemSelector under an ItemBatcher",
			distributedQuery(`"Items":[1,2],"ItemSelector":{"v":` + marked(overCap) + `},"ItemBatcher":{"MaxItemsPerBatch":1}`),
			overCap, "ItemSelector/v",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x := run(t, tt.give, `{}`, echo)
			requireFailure(t, x, statesQueryEvalError, queryCause(tt.wantExpr, tt.wantLocation, overLimit))
			requireSmallHistory(t, x)
		})
	}

	// The refusal to write a variable of an outer scope quotes the value.
	t.Run("a variable of an outer scope", func(t *testing.T) {
		x := run(t, `{"QueryLanguage":"JSONata","StartAt":"A","States":{"A":{"Type":"Pass","Assign":{"a":1},"Next":"S"},
			"S":{"Type":"Parallel","End":true,"Branches":[{"StartAt":"X","States":{"X":{"Type":"Pass","End":true,
				"Assign":{"a":`+marked(overCap)+`}}}}]}}}`, `{}`, nil)
		<-x.Done()

		require.Equal(t, statesQueryEvalError, deref(x.Result().Error))
		require.Contains(t, deref(x.Result().Cause), overLimit)
		requireSmallHistory(t, x)
	})

	t.Run("one string over the engine's limit", func(t *testing.T) {
		const expr = `$pad('', 5000000)`

		requireFailure(t, run(t, passOutput(marked(expr)), `{}`, nil), statesQueryEvalError,
			queryCause(expr, fieldOutput, overLimit))
	})
}

// An Output over 256 KiB and under the cap fails as one of a JSONPath state
// does.
func Test_JSONata_outputOverStateLimit(t *testing.T) {
	output := func(length int) string { return passOutput(fmt.Sprintf(`"{%% $pad('', %d) %%}"`, length)) }

	x := run(t, output(fullVariable-1), `{}`, nil)
	<-x.Done()
	require.Equal(t, StatusSucceeded, x.Result().Status, deref(x.Result().Cause))

	for _, length := range []int{fullVariable, 1_000_000} {
		requireFailure(t, run(t, output(length), `{}`, nil), statesDataLimit,
			"The state/task 'S' returned a result with a size exceeding the maximum number of bytes service limit.")
	}
}

// A whole number comes back as an integer with the digits JavaScript prints.
func Test_JSONata_wholeNumbers(t *testing.T) {
	for give, want := range map[string]string{
		`9007199254740993`:     `9007199254740992`,
		`1234567890123456789`:  `1234567890123456800`,
		`-1234567890123456789`: `-1234567890123456800`,
		`1e18`:                 `1000000000000000000`,
		// The largest double under 2^63, and 2^63.
		`9223372036854774784`: `9223372036854775000`,
		`9223372036854775807`: `9.223372036854776e+18`,
		// -2^63, whose JavaScript digits, -9223372036854776000, are under it,
		// and the next double.
		`-9223372036854775808`: `-9223372036854775808`,
		`-9223372036854777856`: `-9.223372036854778e+18`,
	} {
		t.Run(give, func(t *testing.T) {
			requireOutput(t, passOutput(`"{% $states.input %}"`), give, want)
		})
	}
}

const (
	oneVariable    = "The size of the variable 'a' is over the maximum of 262144 bytes."
	oneAssign      = "The size of the variables of one Assign is over the maximum of 262144 bytes."
	storedVariable = "The size of all variables of the execution is over the maximum of 10485760 bytes."
)

// assignment is the fields of a Pass state in language that assigns to each of
// names the member v of its input, and passes nothing on.
func assignment(language string, names ...string) string {
	fields := make([]string, len(names))

	for i, name := range names {
		fields[i] = `"` + name + `.$":"$.v"`
		if language == JSONata {
			fields[i] = `"` + name + `":"{% $states.input.v %}"`
		}
	}

	return `"Type":"Pass","QueryLanguage":"` + language + `","Assign":{` + strings.Join(fields, ",") + `}`
}

// assignments is a machine that assigns the member v of its input to each of
// names, one state after the other, and ends with the output 1.
func assignments(language string, names []string) string {
	states := make([]string, 0, len(names)+1)

	for i, name := range names {
		states = append(states, fmt.Sprintf(`"S%d":{%s,"Next":"S%d"}`, i, assignment(language, name), i+1))
	}

	states = append(states, fmt.Sprintf(`"S%d":{"Type":"Pass","Result":1,"End":true}`, len(names)))

	return `{"StartAt":"S0","States":{` + strings.Join(states, ",") + `}}`
}

func variables(count int) []string {
	names := make([]string, count)
	for i := range names {
		names[i] = fmt.Sprint("v", i)
	}

	return names
}

// valueOf is an input whose member v is a string of length bytes. It is under
// 256 KiB with its member only when length is.
func valueOf(length int) string { return `{"v":"` + strings.Repeat("x", length) + `"}` }

func Test_variableLimits(t *testing.T) {
	const half = 128*1024 - 2

	// The states of a chain hand v on, which has to stay under the limit of a
	// state's output: 41 variables of this length pass 10 MiB, 40 do not.
	const chained = 256*1024 - 100

	one := func(language string, names ...string) string {
		output := `"OutputPath":null`
		if language == JSONata {
			output = `"Output":{}`
		}

		return `{"StartAt":"S","States":{"S":{` + assignment(language, names...) + `,` + output + `,"End":true}}}`
	}

	for _, language := range []string{JSONPath, JSONata} {
		t.Run(language, func(t *testing.T) {
			for _, tt := range []struct {
				name       string
				definition string
				length     int
				want       string
			}{
				{"one at the limit", one(language, "a"), fullVariable, ""},
				{"one over it", one(language, "a"), fullVariable + 1, oneVariable},
				{"two at the limit", one(language, "a", "b"), half, ""},
				{"two over it", one(language, "a", "b"), half + 1, oneAssign},
				{"all under the limit", assignments(language, variables(40)), chained, ""},
				{"all over it", assignments(language, variables(41)), chained, storedVariable},
				{"one replaced", assignments(language, slices.Repeat([]string{"a"}, 41)), chained, ""},
			} {
				t.Run(tt.name, func(t *testing.T) {
					x := run(t, tt.definition, valueOf(tt.length), nil)

					if tt.want != "" {
						requireFailure(t, x, statesDataLimit, tt.want)

						return
					}

					<-x.Done()
					require.Equal(t, StatusSucceeded, x.Result().Status, deref(x.Result().Cause))
				})
			}
		})
	}
}

// A state whose Assign is over a limit sets none of its variables.
func Test_variableLimits_storeNothing(t *testing.T) {
	requireTask(t, `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{`+testCall+`,"End":true,
		"Assign":{"small":1,"large":"{% $pad('', 262143) %}"},
		"Catch":[{"ErrorEquals":["States.DataLimitExceeded"],"Next":"C","Output":"{% $exists($small) %}"}]},
		"C":{"Type":"Pass","End":true}}}`, `{}`, echo, `false`)
}

// fullItem is the states of a Map item or a branch that sets a variable of
// 256 KiB and then runs the state W, whose fields are given.
func fullItem(fields string) string {
	return `{"StartAt":"V","States":{"V":{"Type":"Pass","Assign":{"a":"{% $pad('', 262142) %}"},"Output":1,"Next":"W"},
		"W":{` + fields + `,"End":true}}}`
}

// The variables of an iteration or a branch count until it ends.
func Test_variableLimits_freed(t *testing.T) {
	const (
		wait = `"Type":"Wait","Seconds":1`
		pass = `"Type":"Pass"`
		mode = `"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},`
	)

	items := func(processor, fields string) string {
		return queryState(`"Type":"Map","Items":"{% [1..41] %}","Output":1,"ItemProcessor":{` + processor +
			strings.TrimPrefix(fullItem(fields), `{`))
	}

	outcome := func(t *testing.T, definition string) Result {
		t.Helper()

		var r Result

		synctest.Test(t, func(t *testing.T) {
			x := run(t, definition, `{}`, nil)
			<-x.Done()

			r = x.Result()
		})

		return r
	}

	t.Run("one iteration after the other", func(t *testing.T) {
		require.Equal(t, StatusSucceeded, outcome(t, items(``, pass)).Status)
	})

	t.Run("iterations at once", func(t *testing.T) {
		r := outcome(t, items(``, wait))
		require.Equal(t, StatusFailed, r.Status)
		require.Contains(t, deref(r.Cause), "'States.DataLimitExceeded'")
	})

	// An item of a distributed Map is an execution of its own.
	t.Run("distributed items at once", func(t *testing.T) {
		require.Equal(t, StatusSucceeded, outcome(t, items(mode, wait)).Status)
	})

	// The failure cancels the first branch, which has ended: what it held is
	// not taken off twice, which would leave room for the 41st item.
	t.Run("a branch that ended before its sibling failed", func(t *testing.T) {
		r := outcome(t, `{"QueryLanguage":"JSONata","StartAt":"P","States":{"P":{"Type":"Parallel","Next":"M",
			"Branches":[`+fullItem(pass)+`,{"StartAt":"F","States":{"F":{"Type":"Fail","Error":"E"}}}],
			"Catch":[{"ErrorEquals":["E"],"Next":"M"}]},
			"M":{"Type":"Map","Items":"{% [1..41] %}","ItemProcessor":`+fullItem(wait)+`,"Output":1,"End":true}}}`)
		require.Equal(t, StatusFailed, r.Status)
		require.Contains(t, deref(r.Cause), "'States.DataLimitExceeded'")
	})

	t.Run("a cancelled branch", func(t *testing.T) {
		r := outcome(t, `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Parallel","End":true,
			"Branches":[`+fullItem(wait)+`,{"StartAt":"F","States":{"F":{"Type":"Fail","Error":"E"}}}],
			"Retry":[{"ErrorEquals":["E"],"IntervalSeconds":2,"BackoffRate":1,"MaxAttempts":45}],
			"Catch":[{"ErrorEquals":["States.ALL"],"Next":"C","Output":"{% $states.errorOutput.Error %}"}]},
			"C":{"Type":"Pass","End":true}}}`)
		require.Equal(t, StatusSucceeded, r.Status, deref(r.Cause))
		require.Equal(t, `"E"`, Compact(r.Output))
	})
}

// Evaluations too short to count alone add up to the steps of a turn: one more
// passes the millisecond that those before it left a nanosecond short.
func Test_JSONata_shortEvaluationsCount(t *testing.T) {
	prog, err := ParseProgram(passOutput(`"{% 1 %}"`))
	require.NoError(t, err)

	x := newExecution(Config{Program: prog, Host: fakeHost{}})

	x.lockTurn()
	defer x.unlockTurn()

	x.evaluated = time.Millisecond - 1

	_, err = x.evaluate(prog.States["S"].queries[fieldOutput].query, nil)
	require.NoError(t, err)
	require.Positive(t, x.steps)
	require.Less(t, x.evaluated, time.Millisecond)
}

// A field of one value is held to 256 KiB too, and what the cause of a failure
// quotes of a value is cut there: a failure caught in a loop is kept each time.
func Test_JSONata_singleValueSize(t *testing.T) {
	const (
		large  = `"{% $pad('', 1000000) %}"`
		object = `{ 'a': $pad('', 1000000) }`
	)

	for _, tt := range []struct{ name, give, field string }{
		{"a number", taskState(`"TimeoutSeconds":` + large), fieldTimeoutSeconds},
		{"a timestamp", queryState(`"Type":"Wait","Timestamp":` + large), fieldTimestamp},
		{
			"the cause of a Fail",
			`{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Fail","Cause":` + large + `}}}`, fieldCause,
		},
		{"a role", taskState(`"Credentials":{"RoleArn":` + large + `}`), fieldCredentials},
	} {
		t.Run(tt.name, func(t *testing.T) {
			x := run(t, tt.give, `{}`, echo)
			requireFailure(t, x, statesDataLimit,
				"The size of the field '"+tt.field+"' is over the maximum of 262144 bytes.")
			requireSmallHistory(t, x)
		})
	}

	for _, tt := range []struct{ name, give string }{
		{"items that are none", queryState(`"Type":"Map","Items":"{% ` + object + ` %}",` + distributed)},
		{"an object for a number", taskState(`"TimeoutSeconds":{"a":` + large + `}`)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			x := run(t, tt.give, `{}`, echo)
			<-x.Done()

			require.Equal(t, StatusFailed, x.Result().Status)
			require.Contains(t, deref(x.Result().Cause), "...")
			require.Less(t, len(deref(x.Result().Cause)), maxStateBytes+1000)
		})
	}
}

// The input a task, the branches of a Parallel or an item of a Map takes from
// expressions may be as large as a state's input, 256 KiB, and no larger.
func Test_JSONata_inputSize(t *testing.T) {
	const (
		// Every program outputs 1, so that only the input is large.
		program = `"StartAt":"X","States":{"X":{"Type":"Pass","Output":1,"End":true}}}`
		inline  = `"Type":"Map","Items":[1,2],"Output":1,"ItemProcessor":{` + program
		batches = `"Type":"Map","Items":[1,2],"Output":1,"ItemProcessor":{"ProcessorConfig":` +
			`{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},` + program
	)

	one := func(*TaskCall) (any, *Failure) { return int64(1), nil }

	tests := []struct {
		name  string
		field string
		// give is the machine with the expression as its field at %s.
		give string
	}{
		{"a Task", fieldArguments, taskState(`"Arguments":%s,"Output":1`)},
		{
			"a Parallel", fieldArguments,
			queryState(`"Type":"Parallel","Arguments":%s,"Output":1,"Branches":[{` + program + `]`),
		},
		{"an inline Map", fieldItemSelector, queryState(inline + `,"ItemSelector":%s`)},
		{
			"a batched Map", fieldItemSelector,
			queryState(batches + `,"ItemSelector":%s,"ItemBatcher":{"MaxItemsPerBatch":1}`),
		},
		{
			"the input of batches", fieldBatchInput,
			queryState(batches + `,"ItemBatcher":{"MaxItemsPerBatch":1,"BatchInput":%s}`),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			give := func(length int) *Execution {
				return run(t, strings.Replace(tt.give, "%s", fmt.Sprintf(`"{%% $pad('', %d) %%}"`, length), 1), `{}`, one)
			}

			x := give(fullVariable)
			<-x.Done()
			require.Equal(t, StatusSucceeded, x.Result().Status, deref(x.Result().Cause))

			x = give(fullVariable + 1)
			requireFailure(t, x, statesDataLimit,
				"The size of the field '"+tt.field+"' is over the maximum of 262144 bytes.")
			requireSmallHistory(t, x)
		})
	}
}
