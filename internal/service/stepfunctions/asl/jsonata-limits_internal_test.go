package asl

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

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
