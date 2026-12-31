package asl

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// linkStarted is the first event of every execution, as links has it.
	linkStarted = "1<-0 ExecutionStarted"
	// linkFailed is the event of an expression that failed in the first state
	// before the state recorded anything.
	linkFailed  = "3<-0 EvaluationFailed"
	evPassEnter = "PassStateEntered"
	// How the cause of a failed expression goes on.
	nothing     = "returned nothing (undefined)."
	threw       = "threw an error during evaluation. "
	unsupported = "returned an unsupported result type."
	notFunction = threw + "T1006: Attempted to invoke a non-function"
)

// queryState is a JSONata machine of the one state S, whose fields are given.
func queryState(fields string) string {
	return `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{` + fields + `,"End":true}}}`
}

// passOutput is a JSONata machine of one Pass state with the Output given.
func passOutput(output string) string { return queryState(`"Type":"Pass","Output":` + output) }

// requireOutput runs definition and checks the output it succeeds with.
func requireOutput(t *testing.T, definition, input, want string) *Execution {
	t.Helper()

	x := run(t, definition, input, nil)
	<-x.Done()

	r := x.Result()
	require.Equal(t, StatusSucceeded, r.Status, "%s: %s", deref(r.Error), deref(r.Cause))
	require.Equal(t, want, Compact(r.Output))

	return x
}

// links are the events of x as "<id><-<previous id> <type>".
func links(x *Execution) []string {
	history := x.History()
	out := make([]string, len(history))

	for i, ev := range history {
		out[i] = fmt.Sprintf("%d<-%d %s", *ev.Id, *ev.PreviousEventId, *ev.Type)
	}

	return out
}

// failedEarly are the links of an execution whose first state, entered with
// the event given, fails on an expression before it records anything: the
// failure's event follows event 0, as the entered event does.
func failedEarly(entered string) []string {
	return []string{linkStarted, "2<-0 " + entered, linkFailed, "4<-3 ExecutionFailed"}
}

// evaluationFailed are the details of the EvaluationFailed events of x.
func evaluationFailed(x *Execution) []*sfnapi.EvaluationFailedEventDetails {
	var out []*sfnapi.EvaluationFailedEventDetails

	for _, ev := range x.History() {
		if ev.EvaluationFailedEventDetails != nil {
			out = append(out, ev.EvaluationFailedEventDetails)
		}
	}

	return out
}

// queryCause is the cause of the expression expr that failed at location in
// the state S, entered as the second event.
func queryCause(expr, location, problem string) string {
	return "An error occurred while executing the state 'S' (entered at the event id #2). The JSONata expression '" +
		expr + "' specified for the field '" + location + "' " + problem
}

func Test_JSONata_output(t *testing.T) {
	tests := []struct {
		name       string
		giveOutput string
		giveInput  string
		wantOutput string
	}{
		{"an expression", `"{% $states.input.a + 1 %}"`, aOne, `2`},
		{
			"expressions nested in JSON", `{"x":["{% $states.input.a %}",{"y":"{%$states.input.a%}"}],"z":true}`,
			aOne, `{"x":[1,{"y":1}],"z":true}`,
		},
		{"a literal", `42`, aOne, `42`},
		{"a null", `[null,1]`, aOne, `[null,1]`},
		{"a string that is not quite an expression", `" {% 1 %}"`, aOne, `" {% 1 %}"`},
		{"a null result", `["{% $states.input.n %}"]`, `{"n":null}`, `[null]`},
		{"key order", `"{% $states.input %}"`, `{"z":1,"a":{"y":2,"b":3}}`, `{"z":1,"a":{"y":2,"b":3}}`},
		{"numbers", `"{% [3/2, 3/3, 1e20, -0] %}"`, `{}`, `[1.5,1,1e+20,0]`},
		{"$states holds what the state has", `"{% $keys($states) %}"`, `{}`, `["input","context"]`},
		{"the context object", `"{% $states.context.State.Name & $states.context.Execution.Name %}"`, `{}`, `"Se"`},
		{"the execution's input", `"{% $states.context.Execution.Input %}"`, aOne, aOne},
		{"a member the expression spaces out", `"{% $states . input . a %}"`, aOne, `1`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireOutput(t, passOutput(tt.giveOutput), tt.giveInput, tt.wantOutput)
		})
	}

	t.Run("no Output is the input", func(t *testing.T) {
		requireOutput(t, queryState(`"Type":"Pass"`), `{"n":1.5,"b":[null]}`, `{"n":1.5,"b":[null]}`)
	})

	t.Run("a Succeed state", func(t *testing.T) {
		requireOutput(t, `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Succeed",
			"Output":{"a":"{% $states.input.a %}"}}}}`, `{"a":1,"b":2}`, aOne)
	})
}

// A variable reference reads the value the variable had when the state was
// entered, in Assign and in Output.
func Test_JSONata_assign(t *testing.T) {
	x := requireOutput(t, `{"QueryLanguage":"JSONata","StartAt":"A","States":{
		"A":{"Type":"Pass","Assign":{"x":3,"a":"{% $states.input.six %}","lit":{"k":["v"]}},"Next":"B"},
		"B":{"Type":"Pass","Assign":{"x":"{% $a %}","nextX":"{% $x %}","a":"text"},
			"Output":{"x":"{% $x %}","a":"{% $a %}"},"Next":"C"},
		"C":{"Type":"Pass","Output":"{% [$states.input.x, $states.input.a, $x, $nextX, $a, $lit.k] %}","End":true}}}`,
		`{"six":6}`, `[3,6,6,3,"text","v"]`)

	history := x.History()
	require.Equal(t, map[string]string{"x": "3", "a": "6", "lit": `{"k":["v"]}`},
		history[2].StateExitedEventDetails.AssignedVariables)
	require.Equal(t, map[string]string{"x": "6", "nextX": "3", "a": `"text"`},
		history[4].StateExitedEventDetails.AssignedVariables)
}

// States of the two languages in one machine read each other's variables.
func Test_JSONata_mixedLanguages(t *testing.T) {
	requireOutput(t, `{"StartAt":"P","States":{
		"P":{"Type":"Pass","Assign":{"fromPath":{"n":1}},"Next":"Q"},
		"Q":{"Type":"Pass","QueryLanguage":"JSONata","Assign":{"fromQuery":"{% $fromPath.n + 1 %}"},"Next":"R"},
		"R":{"Type":"Pass","Parameters":{"v.$":"$fromQuery","w.$":"$fromPath.n"},"End":true}}}`, `{}`, `{"v":2,"w":1}`)
}

// The states of a Parallel or a Map default to the machine's query language,
// not to that of the state that holds them.
func Test_JSONata_nestedLanguage(t *testing.T) {
	prog, err := ParseProgram(`{"StartAt":"P","States":{
		"P":{"Type":"Parallel","QueryLanguage":"JSONata","Next":"M","Branches":[{"StartAt":"I","States":{
			"I":{"Type":"Pass","Parameters":{"a.$":"$.a"},"End":true},
			"J":{"Type":"Pass","QueryLanguage":"JSONata","End":true}}}]},
		"M":{"Type":"Map","QueryLanguage":"JSONata","End":true,"ItemProcessor":{"StartAt":"K","States":{
			"K":{"Type":"Pass","End":true}}}}}}`)
	require.NoError(t, err)

	branch, processor := prog.States["P"].Branches[0].States, prog.States["M"].Processor.States

	require.Equal(t, []string{JSONata, JSONPath, JSONata, JSONPath}, []string{
		prog.States["P"].Language, branch["I"].Language, branch["J"].Language, processor["K"].Language,
	})
	require.True(t, prog.UsesJSONata)
}

func Test_JSONata_functions(t *testing.T) {
	const sha256abc = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"

	tests := []struct {
		name     string
		giveExpr string
		wantText string
	}{
		{"partition", `$partition([1,2,3,4,5], 2)`, `[[1,2],[3,4],[5]]`},
		{"partition by more than there are", `$partition([1], 5)`, `[[1]]`},
		{"partition rounds the size down", `$partition([1,2,3], 2.9)`, `[[1,2],[3]]`},
		{"range", `$range(0, 10, 3)`, `[0,3,6,9]`},
		{"range down", `$range(3, 1, -1)`, `[3,2,1]`},
		{"range of one is the number", `$range(1, 9, 9)`, `1`},
		{"range the wrong way", `$range(1, 9, -1)`, `[]`},
		{"hash MD5", `$hash('abc', 'MD5')`, `"900150983cd24fb0d6963f7d28e17f72"`},
		{"hash SHA-1", `$hash('abc', 'SHA-1')`, `"a9993e364706816aba3e25717850c26c9cd0d89d"`},
		{"hash SHA-256", `$hash('abc', 'SHA-256')`, `"` + sha256abc + `"`},
		{"hash SHA-384", `$length($hash('abc', 'SHA-384'))`, `96`},
		{"hash SHA-512", `$length($hash('abc', 'SHA-512'))`, `128`},
		{"random is under one", `($r := $random(); $r >= 0 and $r < 1 ? 'yes' : 'no')`, `"yes"`},
		{"random of one seed is one number", `$random(7) = $random(7) ? 'yes' : 'no'`, `"yes"`},
		{"random of two seeds is two numbers", `$random(7) = $random(8) ? 'yes' : 'no'`, `"no"`},
		{"uuid", `$match($uuid(), /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/).index`, `0`},
		{"uuid is new each time", `$uuid() = $uuid() ? 'yes' : 'no'`, `"no"`},
		{"parse", `$parse('{"b":[1,null],"a":"x"}')`, `{"b":[1,null],"a":"x"}`},
		{"parse a number", `$parse('-0')`, `0`},
		{"functions take what $map gives", `$map([1,2], $string)`, `["1","2"]`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireOutput(t, passOutput(Compact("{% "+tt.giveExpr+" %}")), `{}`, tt.wantText)
		})
	}

	// A workflow variable of the same name wins over the function.
	t.Run("a variable named as one", func(t *testing.T) {
		requireOutput(t, `{"QueryLanguage":"JSONata","StartAt":"A","States":{
			"A":{"Type":"Pass","Assign":{"range":[7]},"Next":"B"},
			"B":{"Type":"Pass","Output":"{% $range[0] %}","End":true}}}`, `{}`, `7`)
	})
}

func Test_JSONata_failures(t *testing.T) {
	const recursion = `($f := function($n){1 + $f($n)}; $f(1))`

	tests := []struct {
		name        string
		giveExpr    string
		wantProblem string
	}{
		{"undefined", `$nope`, nothing},
		{"$states.result of a Pass", `$states.result`, nothing},
		{"not a function", `$nope(1)`, notFunction},
		{"$eval is not offered", `$eval('1')`, notFunction},
		{"a function as the result", `function($x){$x}`, unsupported},
		{"a function inside the result", `{'f': $sum}`, unsupported},
		{"a bad hash algorithm", `$hash('a', 'CRC')`, threw},
		{"text that is not JSON", `$parse('{')`, threw},
		{"a partition of nothing", `$partition([1], 0)`, threw},
		{"a range that does not move", `$range(1, 2, 0)`, threw},
		{"a range without end", `$range(1, 1e18, 1)`, threw},
		{"syntax", `1 +`, threw},
		{"recursion", recursion, threw + "Stack overflow error"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x := run(t, passOutput(Compact("{% "+tt.giveExpr+" %}")), `{}`, nil)
			<-x.Done()

			r := x.Result()
			require.Equal(t, StatusFailed, r.Status)
			require.Equal(t, statesQueryEvalError, *r.Error)
			require.True(t, strings.HasPrefix(*r.Cause, queryCause(tt.giveExpr, fieldOutput, tt.wantProblem)), *r.Cause)
			require.Equal(t, failedEarly(evPassEnter), links(x))

			details := evaluationFailed(x)
			require.Len(t, details, 1)
			assert.Equal(t, &sfnapi.EvaluationFailedEventDetails{
				Error: new(statesQueryEvalError), Cause: r.Cause, Location: new(fieldOutput), State: new("S"),
			}, details[0])
		})
	}

	t.Run("a later state", func(t *testing.T) {
		x := run(t, `{"QueryLanguage":"JSONata","StartAt":"A","States":{"A":{"Type":"Pass","Next":"B"},
			"B":{"Type":"Pass","Output":"{% $nope %}","End":true}}}`, `{}`, nil)
		<-x.Done()

		require.Equal(t, []string{
			linkStarted, "2<-0 PassStateEntered", "3<-2 PassStateExited", "4<-3 PassStateEntered",
			"5<-3 EvaluationFailed", "6<-5 ExecutionFailed",
		}, links(x))
		require.Contains(t, *x.Result().Cause, "'B' (entered at the event id #4). ")
	})
}

// A failure names the field and the path in it that holds the expression.
func Test_JSONata_failureLocation(t *testing.T) {
	tests := []struct {
		giveFields   string
		wantLocation string
	}{
		{`"Type":"Pass","Output":{"r":{"s":"{% $nope %}"}}`, "Output/r/s"},
		{`"Type":"Pass","Output":{"r":[1,"{% $nope %}"]}`, "Output/r[1]"},
		{`"Type":"Pass","Assign":{"v":"{% $nope %}"}`, "Assign/v"},
	}

	for _, tt := range tests {
		t.Run(tt.wantLocation, func(t *testing.T) {
			x := run(t, queryState(tt.giveFields), `{}`, nil)
			<-x.Done()

			details := evaluationFailed(x)
			require.Len(t, details, 1)
			require.Equal(t, tt.wantLocation, *details[0].Location)
			require.Equal(t, queryCause(`$nope`, tt.wantLocation, nothing), *details[0].Cause)
		})
	}
}

// The failure of a state inside a Map keeps its name and its cause on the way
// out, and names its own state once.
func Test_JSONata_failureInsideMap(t *testing.T) {
	x := run(t, `{"StartAt":"M","States":{"M":{"Type":"Map","End":true,"ItemProcessor":{"StartAt":"I","States":{
		"I":{"Type":"Pass","QueryLanguage":"JSONata","Output":"{% $nope %}","End":true}}}}}}`, `[1]`, nil)
	<-x.Done()

	require.Equal(t, []string{
		linkStarted, linkMapEnter, linkMapStarted, "4<-3 MapIterationStarted",
		"5<-4 PassStateEntered", "6<-4 EvaluationFailed", "7<-6 MapIterationFailed", "8<-6 MapStateFailed",
		"9<-8 ExecutionFailed",
	}, links(x))

	r := x.Result()
	require.Equal(t, statesQueryEvalError, *r.Error)
	require.Equal(t, "An error occurred while executing the state 'I' (entered at the event id #5). The JSONata "+
		"expression '$nope' specified for the field 'Output' returned nothing (undefined).", *r.Cause)
}

const (
	// runaway is an expression that ends only when it is stopped.
	runaway = `($f := function($n){$f($n + 1)}; $f(1))`
	// runawayBody is a state machine body whose one state runs it.
	runawayBody = `{"StartAt":"R","States":{"R":{"Type":"Pass","QueryLanguage":"JSONata","End":true,
		"Output":"{% ` + runaway + ` %}"}}}`
	catchAll = `"Catch":[{"ErrorEquals":["States.ALL"],"Next":"C"}],"End":true`
)

func Test_JSONata_timeout(t *testing.T) {
	x := run(t, passOutput(`"{% `+runaway+` %}"`), `{}`, nil)
	<-x.Done()

	r := x.Result()
	require.Equal(t, statesQueryEvalError, *r.Error)
	require.Equal(t, queryCause(runaway, fieldOutput, threw+"Expression evaluation timeout"), *r.Cause)
}

// A stop ends an expression that is running, and what it cut short reads as
// the stop and never as a failure: no Catch takes it.
func Test_JSONata_stopWhileEvaluating(t *testing.T) {
	tests := []struct {
		name           string
		giveDefinition string
	}{
		{"top level", runawayBody},
		{"a caught branch", `{"StartAt":"P","States":{"P":{"Type":"Parallel",` + catchAll +
			`,"Branches":[` + runawayBody + `]},"C":{"Type":"Pass","End":true}}}`},
		{"a caught Map item", `{"StartAt":"M","States":{"M":{"Type":"Map",` + catchAll +
			`,"ItemProcessor":` + runawayBody + `},"C":{"Type":"Pass","End":true}}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := run(t, tt.giveDefinition, `[1]`, nil)

				// The history is read while the expression runs, which no lock
				// held over the evaluation would let through.
				awaitEvent(x, evPassEnter)
				require.Equal(t, StatusRunning, x.Result().Status)

				require.True(t, x.Stop(new("Err"), new("why"), time.Now()))
				<-x.Done()

				r := x.Result()
				require.Equal(t, StatusAborted, r.Status)
				require.Equal(t, "Err", *r.Error)
				require.Empty(t, evaluationFailed(x))

				types := eventTypes(x)
				require.Equal(t, "ExecutionAborted", types[len(types)-1])
				require.NotContains(t, types, evExecutionFailed)
				require.False(t, x.Stop(nil, nil, time.Now()), "a stopped execution stops once")
			})
		})
	}
}

// awaitEvent waits until the last event of x is typ. An execution whose
// expression is running lets its history be read, so x is evaluating when the
// event comes just before an expression.
//
// The tests that stop runaway call it in a synctest bubble. The clock there
// stands still while an expression runs, so runaway never reaches its time
// limit, and a stop that waits for it hangs the test.
func awaitEvent(x *Execution, typ string) {
	for {
		types := eventTypes(x)
		if len(types) > 0 && types[len(types)-1] == typ {
			return
		}

		runtime.Gosched()
	}
}

// Executions stopped at any point of an evaluation end, with their readers
// let through, and leave no goroutine behind: the bubble would not end with
// one.
func Test_JSONata_stopLeavesNothingRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup

		for i := range 32 {
			wg.Go(func() {
				x := run(t, `{"StartAt":"P","States":{"P":{"Type":"Parallel","End":true,"Branches":[`+
					runawayBody+`,`+runawayBody+`]}}}`, `{}`, nil)

				wg.Go(func() { _ = x.History() })

				for range i * 20 {
					runtime.Gosched()
				}

				assert.True(t, x.Stop(nil, nil, time.Now()))
				<-x.Done()
				assert.Equal(t, StatusAborted, x.Result().Status)
			})
		}

		wg.Wait()
	})
}
