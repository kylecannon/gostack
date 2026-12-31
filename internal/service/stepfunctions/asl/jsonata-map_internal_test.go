package asl

import (
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// inline and distributed are the ItemProcessor of a Map state that passes
	// each item on.
	inline = `"ItemProcessor":{"StartAt":"P","States":{` + passItem + `}}`

	distributed = `"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},` +
		`"StartAt":"P","States":{` + passItem + `}}`

	threeItems = `{"items":[1,2,3],"n":2}`

	linkMapEnter   = "2<-0 MapStateEntered"
	linkMapStarted = "3<-2 MapStateStarted"
)

// queryMap is a JSONata machine of the Map state S with the fields given,
// which passes each item on.
func queryMap(fields string) string { return queryState(`"Type":"Map",` + fields + `,` + inline) }

// distributedQuery is queryMap with a distributed processor.
func distributedQuery(fields string) string {
	return queryState(`"Type":"Map",` + fields + `,` + distributed)
}

func Test_JSONata_mapItems(t *testing.T) {
	tests := []struct {
		name       string
		giveFields string
		giveInput  string
		wantOutput string
	}{
		{"an expression", `"Items":"{% $states.input.items[$ > 1] %}"`, threeItems, `[2,3]`},
		{
			"expressions in an array", `"Items":[0,"{% $states.input.n %}",{"a":"{% $states.input.n + 1 %}"}]`, threeItems,
			`[0,2,{"a":3}]`,
		},
		{"a literal", `"Items":[1,"two"]`, `{}`, `[1,"two"]`},
		{"none", `"Items":"{% [] %}"`, `{}`, `[]`},
		{"no Items is the input", `"MaxConcurrency":0`, oneTwo, oneTwo},
		{
			fieldOutput, `"Items":[1,2],"Output":{"sum":"{% $sum($states.result) %}","n":"{% $states.input.n %}"}`, threeItems,
			`{"sum":3,"n":2}`,
		},
		{
			fieldItemSelector,
			`"Items":"{% $states.input.items %}","ItemSelector":{"i":"{% $states.context.Map.Item.Index %}",` +
				`"v":"{% $states.context.Map.Item.Value * $states.input.n %}","lit":"x"}`,
			`{"items":[5,6],"n":2}`, `[{"i":0,"v":10,"lit":"x"},{"i":1,"v":12,"lit":"x"}]`,
		},
		{
			"ItemSelector is one expression", `"Items":[1,2],"ItemSelector":"{% $states.context.Map.Item.Value + 1 %}"`,
			`{}`, `[2,3]`,
		},
		{
			"MaxConcurrency and tolerances",
			`"Items":[1],"MaxConcurrency":"{% $states.input.n %}","ToleratedFailureCount":"{% 1 %}",` +
				`"ToleratedFailurePercentage":"{% 50 %}"`,
			threeItems, `[1]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireOutput(t, queryMap(tt.giveFields), tt.giveInput, tt.wantOutput)
			requireOutput(t, distributedQuery(tt.giveFields), tt.giveInput, tt.wantOutput)
		})
	}

	t.Run("variables", func(t *testing.T) {
		requireOutput(t, `{"QueryLanguage":"JSONata","StartAt":"A","States":{
			"A":{"Type":"Pass","Assign":{"list":[1,2],"k":10},"Next":"M"},
			"M":{"Type":"Map","Items":"{% $list %}","ItemSelector":"{% $states.context.Map.Item.Value * $k %}",
				"ItemProcessor":{"StartAt":"P","States":{
					"P":{"Type":"Pass","Assign":{"own":"{% $states.input + $k %}"},"Next":"Q"},
					"Q":{"Type":"Pass","Output":"{% $own %}","End":true}}},
				"Assign":{"first":"{% $states.result[0] %}"},"Next":"E"},
			"E":{"Type":"Pass","Output":["{% $first %}","{% $states.input %}"],"End":true}}}`,
			`{}`, `[20,[20,30]]`)
	})

	t.Run("a JSONPath machine", func(t *testing.T) {
		requireOutput(t, `{"StartAt":"M","States":{"M":{"Type":"Map","QueryLanguage":"JSONata",
			"Items":"{% $states.input.items %}","ItemProcessor":{"StartAt":"P","States":{
				"P":{"Type":"Pass","Parameters":{"v.$":"$"},"End":true}}},"End":true}}}`,
			threeItems, `[{"v":1},{"v":2},{"v":3}]`)
	})
}

func Test_JSONata_mapItemsFail(t *testing.T) {
	tests := []struct {
		expr string
		want string
	}{
		{`1`, wrongType("array", "number", "1")},
		{`'string'`, wrongType("array", "string", `"string"`)},
		{`true`, wrongType("array", "boolean", "true")},
		{`{'foo': 'bar'}`, wrongType("array", "object", `{"foo":"bar"}`)},
		{`null`, wrongType("array", "null", "null")},
		{`function($x){$x}`, unsupported},
		{nopeExpr, nothing},
	}

	for _, tt := range tests {
		t.Run(tt.expr, func(t *testing.T) {
			x := run(t, queryMap(`"Items":"{% `+tt.expr+` %}"`), `{}`, nil)
			requireFailure(t, x, statesQueryEvalError, queryCause(tt.expr, "Items", tt.want))
			require.Equal(t, []string{
				linkStarted, linkMapEnter, linkFailed, "4<-3 MapStateFailed", "5<-4 ExecutionFailed",
			}, links(x))
		})
	}

	t.Run("no Items and an input that is no array", func(t *testing.T) {
		x := run(t, queryMap(`"MaxConcurrency":1`), `{"a":1}`, nil)
		requireFailure(t, x, statesQueryEvalError, "An error occurred while executing the state 'S' (entered at the "+
			`event id #2). Map state input must be an array but was: {"a":1}`)
		require.Nil(t, evaluationFailed(x)[0].Location)
	})
}

// The fields of a Map state that take a number fail with what they cannot
// take.
func Test_JSONata_mapNumbersFail(t *testing.T) {
	tests := []struct {
		field string
		expr  string
		want  string
	}{
		{fieldMaxConcurrency, `'1'`, wrongType("number", "string", `"1"`)},
		{fieldMaxConcurrency, `-1`, outOfRange("a non-negative integer", "-1")},
		{fieldToleratedCount, `-1`, outOfRange("a non-negative integer", "-1")},
		{fieldToleratedPercentage, `100.5`, outOfRange("a number between 0 and 100", "100.5")},
		{fieldToleratedPercentage, nopeExpr, nothing},
	}

	for _, tt := range tests {
		t.Run(tt.field+" "+tt.expr, func(t *testing.T) {
			x := run(t, queryMap(`"Items":[1],"`+tt.field+`":"{% `+tt.expr+` %}"`), `{}`, nil)
			requireFailure(t, x, statesQueryEvalError, queryCause(tt.expr, tt.field, tt.want))
		})
	}
}

func outOfRange(want, got string) string {
	return "returned a value that is out of range. Expected " + want + ", but was: " + got
}

func Test_JSONata_itemSelectorFails(t *testing.T) {
	x := run(t, queryMap(`"Items":[1,2],"MaxConcurrency":1,"ItemSelector":{"a":"{% $nope %}"}`), `{}`, nil)
	requireFailure(t, x, statesQueryEvalError, queryCause(nopeExpr, "ItemSelector/a", nothing))
	require.Equal(t, []string{
		linkStarted, linkMapEnter, linkMapStarted, "4<-3 MapIterationStarted", "5<-4 EvaluationFailed",
		"6<-5 MapIterationFailed", "7<-5 MapStateFailed", "8<-7 ExecutionFailed",
	}, links(x))
}

func Test_JSONata_mapCatch(t *testing.T) {
	caught := func(fields string) string {
		return `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Map",` + fields + `,` + inline +
			`,"Catch":[{"ErrorEquals":["States.QueryEvaluationError"],"Next":"C",
				"Assign":{"e":"{% $states.errorOutput.Error %}"},"Output":"{% $states.input.n %}"}],"End":true},
			"C":{"Type":"Pass","Output":["{% $e %}","{% $states.input %}"],"End":true}}}`
	}

	for _, field := range []string{fieldItems, fieldMaxConcurrency, fieldItemSelector} {
		fields := `"` + field + `":"{% $nope %}"`
		if field != fieldItems {
			fields += `,"Items":[1]`
		}

		t.Run(field, func(t *testing.T) {
			requireOutput(t, caught(fields), `{"n":7}`, `["States.QueryEvaluationError",7]`)
		})
	}
}

// A failed Items is evaluated again by a retry.
func Test_JSONata_mapRetry(t *testing.T) {
	x := run(t, queryMap(`"Items":"{% $states.context.State.RetryCount = 0 ? $nope : [1] %}",`+
		`"Retry":[{"ErrorEquals":["States.QueryEvaluationError"],"IntervalSeconds":0,"MaxAttempts":1}]`), `{}`, nil)
	<-x.Done()

	require.Equal(t, StatusSucceeded, x.Result().Status, deref(x.Result().Cause))
	require.Equal(t, one, Compact(x.Result().Output))
}

func Test_JSONata_mapRun(t *testing.T) {
	x := run(t, distributedQuery(`"Items":[1],"MaxConcurrency":"{% $states.input.n + 0.9 %}",`+
		`"ToleratedFailureCount":"{% $states.input.n + 1 %}","ToleratedFailurePercentage":"{% 12.5 %}"`), threeItems, nil)
	<-x.Done()

	runs := x.MapRuns()
	require.Len(t, runs, 1)
	require.Equal(t, MapRunSucceeded, runs[0].Status)
	require.Equal(t, int64(2), runs[0].MaxConcurrency)
	require.Equal(t, int64(3), runs[0].ToleratedFailureCount)
	require.InDelta(t, 12.5, runs[0].ToleratedFailurePercentage, 0)
}

func Test_JSONata_toleratedFailures(t *testing.T) {
	failing := func(tolerance string) string {
		return queryState(`"Type":"Map","MaxConcurrency":1,` + tolerance + `"ItemProcessor":{"ProcessorConfig":
			{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"P","States":{
			"P":{"Type":"Pass","Output":"{% $states.input = 2 ? $nope : $states.input %}","End":true}}}`)
	}

	for _, tolerance := range []string{
		`"ToleratedFailureCount":"{% 1 %}",`, `"ToleratedFailurePercentage":"{% 34 %}",`,
	} {
		requireOutput(t, failing(tolerance), oneTwoThree, `[1,null,3]`)
	}

	for _, tolerance := range []string{
		``, `"ToleratedFailureCount":"{% 0 %}",`, `"ToleratedFailurePercentage":"{% 33 %}",`,
	} {
		x := run(t, failing(tolerance), oneTwoThree, nil)
		requireFailure(t, x, statesExceedTolerance, exceedToleranceCause)
	}
}

// readerOf is an ItemReader of the S3 object the input names, whose fields go
// on with more.
func readerOf(more string) string {
	return `"ItemReader":{"Resource":"arn:aws:states:::s3:getObject","ReaderConfig":{"InputType":"JSON"` + more +
		`},"Arguments":{"Bucket":"b","Key":"{% $states.input.key %}"}}`
}

func Test_JSONata_itemReader(t *testing.T) {
	const input = `{"key":"k","max":2.5}`

	files := &s3Files{bodies: map[string]string{"k": oneTwoThree}}

	x := runWith(t, distributedQuery(readerOf(`,"MaxItems":"{% $states.input.max %}"`)), input, files.call)
	require.Equal(t, StatusSucceeded, x.Result().Status, deref(x.Result().Cause))
	require.Equal(t, `[1,2]`, Compact(x.Result().Output))
	require.Equal(t, []string{"getObject k"}, files.calls)

	x = runWith(t, distributedQuery(readerOf(`,"MaxItems":1`)), input, files.call)
	require.Equal(t, one, Compact(x.Result().Output))

	x = runWith(t, distributedQuery(readerOf(``)), `{}`, files.call)
	requireFailure(t, x, statesQueryEvalError,
		queryCause(`$states.input.key`, "ItemReader/Arguments/Key", nothing))
	require.Equal(t, []string{
		linkStarted, linkMapEnter, linkMapStarted, "4<-3 MapRunStarted", "5<-4 EvaluationFailed",
		"6<-5 MapRunFailed", "7<-6 MapStateFailed", "8<-7 ExecutionFailed",
	}, links(x))
	require.Equal(t, MapRunFailed, x.MapRuns()[0].Status)

	x = runWith(t, distributedQuery(readerOf(`,"MaxItems":"{% -1 %}"`)), input, files.call)
	requireFailure(t, x, statesQueryEvalError,
		queryCause(`-1`, "ItemReader/ReaderConfig/MaxItems", outOfRange("a non-negative integer", "-1")))
}

// The members of ReaderConfig that take no expression say so, and nothing is
// read.
func Test_JSONata_readerConfigTakesNoExpression(t *testing.T) {
	for field, member := range map[string]string{
		"InputType":         `"InputType":"{% 'CSV' %}"`,
		"CSVHeaderLocation": `"InputType":"CSV","CSVHeaderLocation":"{% 'GIVEN' %}"`,
		"CSVHeaders":        `"InputType":"CSV","CSVHeaderLocation":"GIVEN","CSVHeaders":["a","{% 'b' %}"]`,
	} {
		t.Run(field, func(t *testing.T) {
			files := &s3Files{bodies: map[string]string{"k": "1,2\n3,4\n"}}

			x := runWith(t, distributedQuery(`"ItemReader":{"Resource":"arn:aws:states:::s3:getObject",`+
				`"ReaderConfig":{`+member+`},"Arguments":{"Bucket":"b","Key":"k"}}`), `{}`, files.call)
			require.Equal(t, StatusFailed, x.Result().Status)
			require.Contains(t, *x.Result().Cause,
				"The field 'ItemReader/ReaderConfig/"+field+"' does not take a JSONata expression.")
			require.Empty(t, files.calls)
		})
	}
}

func Test_JSONata_resultWriter(t *testing.T) {
	const writer = `"ResultWriter":{"Resource":"arn:aws:states:::s3:putObject","Arguments":{"Bucket":"b",` +
		`"Prefix":"{% $states.input.prefix %}"}}`

	files := &s3Files{}

	x := runWith(t, distributedQuery(`"Items":[1],`+writer), `{"prefix":"p"}`, files.call)
	require.Equal(t, StatusSucceeded, x.Result().Status, deref(x.Result().Cause))
	require.Len(t, files.calls, 1)
	assert.True(t, strings.HasPrefix(files.calls[0], "putObject p/"), files.calls[0])

	x = runWith(t, distributedQuery(`"Items":[1],`+writer), `{}`, files.call)
	requireFailure(t, x, statesQueryEvalError,
		queryCause(`$states.input.prefix`, "ResultWriter/Arguments/Prefix", nothing))
}

func Test_itemBatcher(t *testing.T) {
	batched := func(fields string) string { return distributedMap(fields+`,`, passItem) }

	tests := []struct {
		name  string
		give  string
		input string
		want  string
	}{
		{
			"JSONata MaxItemsPerBatch", distributedQuery(`"ItemBatcher":{"MaxItemsPerBatch":2}`), oneTwoThree,
			`[{"Items":[1,2]},{"Items":[3]}]`,
		},
		{
			"JSONata expressions",
			distributedQuery(`"Items":"{% $states.input.items %}","ItemBatcher":{"MaxItemsPerBatch":"{% $states.input.n %}",` +
				`"MaxInputBytesPerBatch":"{% 1000 %}","BatchInput":{"state":"{% $states.context.State.Name %}"}}`),
			threeItems, `[{"BatchInput":{"state":"S"},"Items":[1,2]},{"BatchInput":{"state":"S"},"Items":[3]}]`,
		},
		{
			"JSONata BatchInput is one expression",
			distributedQuery(`"ItemBatcher":{"MaxItemsPerBatch":5,"BatchInput":"{% $count($states.input) %}"}`), oneTwoThree,
			`[{"BatchInput":3,"Items":[1,2,3]}]`,
		},
		{
			"the ItemSelector comes first",
			distributedQuery(`"ItemBatcher":{"MaxItemsPerBatch":2},"ItemSelector":{"i":"{% $states.context.Map.Item.Index %}"}`),
			oneTwoThree, `[{"Items":[{"i":0},{"i":1}]},{"Items":[{"i":2}]}]`,
		},
		{
			// {"Items":["aaaa","bbbb"]} is 25 bytes.
			"MaxInputBytesPerBatch", distributedQuery(`"ItemBatcher":{"MaxInputBytesPerBatch":25}`),
			`["aaaa","bbbb","cccc"]`, `[{"Items":["aaaa","bbbb"]},{"Items":["cccc"]}]`,
		},
		{
			"an item larger than MaxInputBytesPerBatch", distributedQuery(`"ItemBatcher":{"MaxInputBytesPerBatch":5}`),
			oneTwo, `[{"Items":[1]},{"Items":[2]}]`,
		},
		{"no items", distributedQuery(`"ItemBatcher":{"MaxItemsPerBatch":2}`), `[]`, `[]`},
		{
			"JSONPath MaxItemsPerBatch", batched(`"ItemBatcher":{"MaxItemsPerBatch":2}`), oneTwoThree,
			`[{"Items":[1,2]},{"Items":[3]}]`,
		},
		{
			"JSONPath paths", batched(`"ItemsPath":"$.items","ItemBatcher":{"MaxItemsPerBatchPath":"$.n",` +
				`"MaxInputBytesPerBatchPath":"$.b","BatchInput":{"n.$":"$.n"}},"ItemSelector":{"v.$":"$$.Map.Item.Value"}`),
			`{"items":[1,2,3],"n":"2","b":"1000"}`,
			`[{"BatchInput":{"n":"2"},"Items":[{"v":1},{"v":2}]},{"BatchInput":{"n":"2"},"Items":[{"v":3}]}]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireOutput(t, tt.give, tt.input, tt.want)
		})
	}
}

// A map run counts the items of its batches, and tolerates failures by them.
func Test_itemBatcher_counts(t *testing.T) {
	failing := func(fields string) string {
		return queryState(`"Type":"Map","MaxConcurrency":1,"ItemBatcher":{"MaxItemsPerBatch":2},` + fields +
			`"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"P","States":{
			"P":{"Type":"Pass","Output":"{% $states.input.Items[0] = 1 ? $nope : 'ok' %}","End":true}}}`)
	}

	x := requireOutput(t, failing(`"ToleratedFailureCount":2,`), oneTwoThree, `[null,"ok"]`)
	runs := x.MapRuns()
	require.Equal(t, MapRunCounts{Failed: 2, Succeeded: 1, ResultsWritten: 1, Total: 3}, runs[0].Items)
	require.Equal(t, MapRunCounts{Failed: 1, Succeeded: 1, ResultsWritten: 1, Total: 2}, runs[0].Executions)

	x = run(t, failing(`"ToleratedFailureCount":1,`), oneTwoThree, nil)
	requireFailure(t, x, statesExceedTolerance, exceedToleranceCause)

	x = run(t, failing(`"ToleratedFailurePercentage":66,`), oneTwoThree, nil)
	requireFailure(t, x, statesExceedTolerance, exceedToleranceCause)
}

func Test_itemBatcher_fails(t *testing.T) {
	x := run(t, distributedQuery(`"ItemBatcher":{"MaxItemsPerBatch":"{% 0 %}"}`), oneTwoThree, nil)
	requireFailure(t, x, statesQueryEvalError,
		queryCause(`0`, "ItemBatcher/MaxItemsPerBatch", outOfRange("a positive integer", "0")))
	require.Equal(t, MapRunFailed, x.MapRuns()[0].Status)

	x = run(t, distributedQuery(`"ItemBatcher":{"MaxItemsPerBatch":1},"ItemSelector":"{% $nope %}"`), oneTwoThree, nil)
	requireFailure(t, x, statesQueryEvalError, queryCause(nopeExpr, "ItemSelector", nothing))

	x = run(t, distributedMap(`"ItemsPath":"$.items","ItemBatcher":{"MaxItemsPerBatchPath":"$.n"},`, passItem),
		`{"items":[1],"n":"x"}`, nil)
	<-x.Done()

	require.Equal(t, StatusFailed, x.Result().Status)
	require.Contains(t, deref(x.Result().Cause),
		`The MaxItemsPerBatchPath field refers to value "x" which is not a valid integer: $.n`)
}

const twoBranches = `"Branches":[{"StartAt":"X","States":{"X":{"Type":"Pass","End":true}}},
	{"StartAt":"Y","States":{"Y":{"Type":"Pass","Output":"{% $states.input.a %}","End":true}}}]`

func Test_JSONata_parallel(t *testing.T) {
	tests := []struct {
		name string
		give string
		want string
	}{
		{"the input", ``, `[{"a":1},1]`},
		{"Arguments", `"Arguments":{"a":"{% $states.input.a + 1 %}"},`, `[{"a":2},2]`},
		{
			"Output", `"Arguments":{"a":5},"Output":{"in":"{% $states.input.a %}","out":"{% $states.result[1] %}"},`,
			`{"in":1,"out":5}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireOutput(t, queryState(`"Type":"Parallel",`+tt.give+twoBranches), aOne, tt.want)
		})
	}

	t.Run("variables", func(t *testing.T) {
		requireOutput(t, `{"QueryLanguage":"JSONata","StartAt":"A","States":{
			"A":{"Type":"Pass","Assign":{"k":10},"Next":"S"},
			"S":{"Type":"Parallel","Branches":[{"StartAt":"X","States":{
				"X":{"Type":"Pass","Output":"{% $k + 1 %}","End":true}}}],
				"Assign":{"k":"{% $states.result[0] %}"},"Next":"E"},
			"E":{"Type":"Pass","Output":"{% $k %}","End":true}}}`, `{}`, `11`)
	})
}

// A failure of a Parallel state's Arguments can be retried and caught, as AWS
// documents for every state that has a Catch.
func Test_JSONata_parallelFails(t *testing.T) {
	x := run(t, queryState(`"Type":"Parallel","Arguments":"{% $nope %}",`+twoBranches), `{}`, nil)
	requireFailure(t, x, statesQueryEvalError, queryCause(nopeExpr, fieldArguments, nothing))
	require.Equal(t, []string{
		linkStarted, "2<-0 ParallelStateEntered", linkFailed, "4<-3 ParallelStateFailed", "5<-4 ExecutionFailed",
	}, links(x))

	requireOutput(t, `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Parallel",
		"Arguments":"{% $nope %}",`+twoBranches+`,"Catch":[{"ErrorEquals":["States.ALL"],"Next":"C",
		"Output":"{% $states.errorOutput.Error %}"}],"End":true},"C":{"Type":"Pass","End":true}}}`,
		`{}`, `"States.QueryEvaluationError"`)

	// The branch's failure keeps its own state and event.
	x = run(t, queryState(`"Type":"Parallel","Branches":[{"StartAt":"X","States":{"X":{"Type":"Pass",
		"Output":"{% $nope %}","End":true}}}]`), `{}`, nil)
	requireFailure(t, x, statesQueryEvalError, "An error occurred while executing the state 'X' (entered at the event id "+
		"#4). The JSONata expression '$nope' specified for the field 'Output' "+nothing)
}

// A stop interrupts the expression a Map iteration runs.
func Test_JSONata_mapStop(t *testing.T) {
	for name, fields := range map[string]string{
		fieldItems:        `"Items":"{% ` + runaway + ` %}"`,
		fieldItemSelector: `"Items":[1,2],"ItemSelector":"{% ` + runaway + ` %}"`,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				last := "MapStateEntered"
				if name == fieldItemSelector {
					last = "MapIterationStarted"
				}

				x := run(t, queryMap(fields), `{}`, nil)
				awaitEvent(x, last)
				require.True(t, x.Stop(new("E"), new("c"), time.Now()))
				<-x.Done()

				require.Equal(t, StatusAborted, x.Result().Status)

				types := eventTypes(x)
				require.Equal(t, "ExecutionAborted", types[len(types)-1])
				require.NotContains(t, types, evEvaluationFailed)
			})
		})
	}
}

// The failure of an expression passes through every Parallel and Map around
// its state, whatever their language.
func Test_JSONata_failureTwoLevelsDown(t *testing.T) {
	x := run(t, `{"StartAt":"P","States":{"P":{"Type":"Parallel","End":true,"Branches":[{"StartAt":"M","States":{
		"M":{"Type":"Map","End":true,"ItemProcessor":{"StartAt":"I","States":{
			"I":{"Type":"Pass","QueryLanguage":"JSONata","Output":"{% $nope %}","End":true}}}}}}]}}}`, `[1]`, nil)
	requireFailure(t, x, statesQueryEvalError, "An error occurred while executing the state 'I' (entered at the event id "+
		"#7). The JSONata expression '$nope' specified for the field 'Output' "+nothing)
}

// An item of a distributed Map leaves no event of its failed expression in
// the history.
func Test_JSONata_mutedItem(t *testing.T) {
	x := run(t, distributedQuery(`"Items":[1],"ItemSelector":"{% $nope %}","ToleratedFailureCount":1`), `{}`, nil)
	<-x.Done()

	require.Equal(t, StatusSucceeded, x.Result().Status, deref(x.Result().Cause))
	require.NotContains(t, eventTypes(x), evEvaluationFailed)

	out, err := json.Marshal(x.Result().Output)
	require.NoError(t, err)
	require.JSONEq(t, `[null]`, string(out))
}
