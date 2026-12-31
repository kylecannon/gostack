package asl

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	nopeExpr = `$nope`
	// testCall is the type and resource of a Task state of the test
	// integration.
	testCall = `"Type":"Task","Resource":"arn:aws:states:::test:call"`
)

// taskState is a JSONata machine of the Task state S with the fields given,
// and the state C that a Catch may go to.
func taskState(fields string) string {
	return `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{` + testCall + `,` + fields +
		`,"End":true},"C":{"Type":"Pass","End":true}}}`
}

// echo is a Task that answers with its parameters.
func echo(call *TaskCall) (any, *Failure) { return call.Parameters, nil }

// requireFailure waits for x, which fails with the error and cause given.
func requireFailure(t *testing.T, x *Execution, wantError, wantCause string) {
	t.Helper()

	<-x.Done()

	r := x.Result()
	require.Equal(t, StatusFailed, r.Status)
	require.Equal(t, wantError, deref(r.Error))
	require.Equal(t, wantCause, deref(r.Cause))
}

// wrongType is how the cause of an expression whose result has another type
// than its field goes on.
func wrongType(want, got, value string) string {
	return "returned an unexpected result type. Expected '" + want + "', but was '" + got + "' for value: " + value
}

func Test_JSONata_taskResult(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := requireTask(t, `{"QueryLanguage":"JSONata","StartAt":"S","States":{
			"S":{`+testCall+`,"Arguments":{"a":"{% $states.input.a + 1 %}","b":["lit"]},
				"Assign":{"r":"{% $states.result.a %}"},"Output":{"got":"{% $states.result %}","in":"{% $states.input %}"},
				"Next":"E"},
			"E":{"Type":"Pass","Output":"{% $states.input ~> |$|{'r': $r}| %}","End":true}}}`, aOne, echo,
			`{"got":{"a":2,"b":["lit"]},"in":{"a":1},"r":2}`)
		require.JSONEq(t, `{"a":2,"b":["lit"]}`, *x.History()[2].TaskScheduledEventDetails.Parameters)
	})

	t.Run("no Output is the result", func(t *testing.T) {
		requireTask(t, taskState(`"Arguments":"{% $states.input %}"`), aOne, echo, aOne)
	})

	t.Run("no Arguments", func(t *testing.T) {
		requireTask(t, taskState(`"Output":"{% $states.result %}"`), aOne, echo, `{}`)
	})
}

// requireTask runs definition with task and checks the output it succeeds
// with.
func requireTask(t *testing.T, definition, input string, task func(*TaskCall) (any, *Failure), want string,
) *Execution {
	t.Helper()

	x := run(t, definition, input, task)
	<-x.Done()

	r := x.Result()
	require.Equal(t, StatusSucceeded, r.Status, "%s: %s", deref(r.Error), deref(r.Cause))
	require.Equal(t, want, Compact(r.Output))

	return x
}

// Arguments that fail leave no TaskFailed event behind.
func Test_JSONata_argumentsFail(t *testing.T) {
	x := run(t, taskState(`"Arguments":{"a":"{% $nope %}"}`), `{}`, echo)
	requireFailure(t, x, statesQueryEvalError, queryCause(nopeExpr, "Arguments/a", nothing))
	require.Equal(t, failedEarly("TaskStateEntered"), links(x))
}

// Output that fails after the task has succeeded follows the task's events.
func Test_JSONata_taskOutputFails(t *testing.T) {
	x := run(t, taskState(`"Output":"{% $states.result.x %}"`), `{}`, echo)
	requireFailure(t, x, statesQueryEvalError, queryCause(`$states.result.x`, fieldOutput, nothing))
	require.Equal(t, []string{
		linkStarted, "2<-0 TaskStateEntered", "3<-2 TaskScheduled", "4<-3 TaskStarted", "5<-4 TaskSucceeded",
		"6<-5 EvaluationFailed", "7<-6 ExecutionFailed",
	}, links(x))
}

func Test_JSONata_catch(t *testing.T) {
	const caught = `"Catch":[{"ErrorEquals":["Other"],"Next":"C"},{"ErrorEquals":["States.ALL"],"Next":"C"`

	tests := []struct {
		name       string
		giveFields string
		wantOutput string
	}{
		{"no Output is the error", caught + `}]`, `{"Error":"E","Cause":"attempt failed"}`},
		{
			fieldOutput, caught + `,"Output":{"e":"{% $states.errorOutput.Error %}","in":"{% $states.input %}"}}]`,
			`{"e":"E","in":{"a":1}}`,
		},
		{
			"$states of a Catch", caught + `,"Output":"{% $keys($states) %}"}]`,
			`["input","context","errorOutput"]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requireTask(t, taskState(tt.giveFields), aOne, failing(1, "E"), tt.wantOutput)
		})
	}

	t.Run("Assign", func(t *testing.T) {
		x := requireTask(t, taskState(caught+`,"Assign":{"c":"{% $states.errorOutput.Cause %}"},"Output":1}]`), aOne,
			failing(1, "E"), `1`)
		history := x.History()
		exited := history[len(history)-4].StateExitedEventDetails
		require.Equal(t, map[string]string{"c": `"attempt failed"`}, exited.AssignedVariables)
	})

	t.Run("Output that fails", func(t *testing.T) {
		x := run(t, taskState(caught+`,"Output":"{% $nope %}"}]`), aOne, failing(1, "Boom"))
		requireFailure(t, x, statesQueryEvalError, queryCause(nopeExpr, "Catch[1]/Output", nothing))
	})

	t.Run("an expression's failure", func(t *testing.T) {
		x := requireTask(t, taskState(`"Arguments":"{% $nope %}","Catch":[{"ErrorEquals":["States.QueryEvaluationError"],`+
			`"Next":"C","Output":"{% $states.errorOutput %}"}]`), aOne, echo,
			Compact(obj("Error", statesQueryEvalError, "Cause", queryCause(nopeExpr, "Arguments", nothing))))
		require.Equal(t, []string{
			linkStarted, "2<-0 TaskStateEntered", linkFailed, "4<-3 TaskStateExited",
		}, links(x)[:4])
	})
}

// A retry evaluates Arguments again, with the retry it is at in the context.
func Test_JSONata_retry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		x := run(t, taskState(`"Arguments":{"n":"{% $states.context.State.RetryCount %}"},"Retry":[{"ErrorEquals":["E"],
			"IntervalSeconds":2,"BackoffRate":3}]`), aOne, failing(2, "E"))
		<-x.Done()

		require.Equal(t, `{"n":2}`, Compact(x.Result().Output))
		require.Equal(t, 8*time.Second, time.Since(start))
	})

	// A failed expression can be retried by name.
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		x := run(t, taskState(`"Arguments":"{% $states.context.State.RetryCount = 1 ? {'ok': true} : $nope %}","Retry":[{
			"ErrorEquals":["States.QueryEvaluationError"],"IntervalSeconds":2}]`), aOne, echo)
		<-x.Done()

		require.Equal(t, `{"ok":true}`, Compact(x.Result().Output))
		require.Equal(t, 2*time.Second, time.Since(start))
	})
}

func Test_JSONata_taskTimeouts(t *testing.T) {
	tests := []struct {
		name        string
		giveFields  string
		wantTimeout int64
		wantBeat    int64
		wantElapsed time.Duration
	}{
		{
			"expressions", `"TimeoutSeconds":"{% $states.input.t * 2 %}","HeartbeatSeconds":"{% $states.input.h %}"`,
			10, 3, 3 * time.Second,
		},
		{"a fraction", `"TimeoutSeconds":"{% $states.input.t + 0.9 %}"`, 5, 0, 5 * time.Second},
		{"literals", `"TimeoutSeconds":7`, 7, 0, 7 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				x := run(t, `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Task",
					"Resource":"arn:aws:states:::test:call.waitForTaskToken",`+tt.giveFields+`,"End":true}}}`,
					`{"t":5,"h":3}`, echo)
				<-x.Done()

				require.Equal(t, statesTimeout, deref(x.Result().Error))
				require.Equal(t, tt.wantElapsed, time.Since(start))

				d := x.History()[2].TaskScheduledEventDetails
				require.Equal(t, tt.wantTimeout, *d.TimeoutInSeconds)

				if tt.wantBeat != 0 {
					require.Equal(t, tt.wantBeat, *d.HeartbeatInSeconds)
				}
			})
		})
	}

	t.Run("not a number", func(t *testing.T) {
		x := run(t, taskState(`"TimeoutSeconds":"{% 'x' %}"`), `{}`, echo)
		requireFailure(t, x, statesQueryEvalError, queryCause(`'x'`, "TimeoutSeconds", wrongType("number", "string", `"x"`)))
	})

	t.Run("out of range", func(t *testing.T) {
		x := run(t, taskState(`"HeartbeatSeconds":"{% 0 %}"`), `{}`, echo)
		requireFailure(t, x, statesQueryEvalError,
			queryCause(`0`, "HeartbeatSeconds", outOfRange("a positive integer", "0")))
	})
}

func Test_JSONata_credentials(t *testing.T) {
	x := requireTask(t, taskState(`"Credentials":{"RoleArn":"{% $states.input.role %}"}`), `{"role":"arn:r"}`,
		func(call *TaskCall) (any, *Failure) { return call.Role, nil }, `"arn:r"`)
	require.Equal(t, "arn:r", *x.History()[2].TaskScheduledEventDetails.TaskCredentials.RoleArn)
}

func Test_JSONata_choice(t *testing.T) {
	// choice has a rule for a string or a literal condition each, and what the
	// rule or the state assigns and puts out.
	const choice = `{"QueryLanguage":"JSONata","StartAt":"S","States":{
		"S":{"Type":"Choice","Default":"D","Assign":{"by":"default"},"Output":"{% 'state' & $states.input.n %}","Choices":[
			{"Condition":false,"Next":"F"},
			{"Condition":"{% $states.input.n = 1 %}","Assign":{"by":"{% $states.input.n %}"},"Output":{"rule":1},"Next":"E"},
			{"Condition":"{% $states.input.n = 2 %}","Next":"E"},
			{"Condition":true,"Assign":{"by":"literal"},"Next":"L"}]},
		"E":{"Type":"Pass","Output":"{% [$states.input, $exists($by) ? $by : 'none'] %}","End":true},
		"L":{"Type":"Pass","Output":["{% $by %}"],"End":true},
		"D":{"Type":"Pass","End":true},"F":{"Type":"Fail"}}}`

	tests := []struct {
		name       string
		giveInput  string
		wantOutput string
	}{
		{"a rule's Assign and Output", `{"n":1}`, `[{"rule":1},1]`},
		{"a rule without them", `{"n":2}`, `[{"n":2},"none"]`},
		{"a literal condition", `{"n":3}`, `["literal"]`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { requireOutput(t, choice, tt.giveInput, tt.wantOutput) })
	}

	t.Run("the default's Assign and Output", func(t *testing.T) {
		requireOutput(t, `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Choice","Default":"D",
			"Assign":{"by":"default"},"Output":"{% 'state' & $states.input.a %}",
			"Choices":[{"Condition":"{% $states.input.a = 2 %}","Next":"D"}]},
			"D":{"Type":"Pass","Output":"{% $states.input & $by %}","End":true}}}`, aOne, `"state1default"`)
	})
}

func Test_JSONata_choiceFails(t *testing.T) {
	choice := func(rule string) string {
		return `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Choice","Choices":[{"Condition":false,
			"Next":"E"},{` + rule + `,"Next":"E"}]},"E":{"Type":"Succeed"}}}`
	}

	tests := []struct {
		name, giveRule, wantExpr, wantLocation, wantProblem string
	}{
		{"undefined", `"Condition":"{% $nope %}"`, nopeExpr, "Choices[1]/Condition", nothing},
		{
			"not a boolean", `"Condition":"{% 1 %}"`, `1`, "Choices[1]/Condition",
			wrongType("boolean", "number", "1"),
		},
		{"Output", `"Condition":true,"Output":"{% $nope %}"`, nopeExpr, "Choices[1]/Output", nothing},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x := run(t, choice(tt.giveRule), `{}`, nil)
			requireFailure(t, x, statesQueryEvalError, queryCause(tt.wantExpr, tt.wantLocation, tt.wantProblem))
		})
	}

	t.Run("no rule and no Default", func(t *testing.T) {
		x := run(t, choice(`"Condition":"{% 1 = 2 %}"`), `{}`, nil)
		requireFailure(t, x, statesRuntime, "RuntimeError(('No branching option reached in state %s', 'S'))")
	})
}

func Test_JSONata_wait(t *testing.T) {
	tests := []struct {
		name        string
		giveFields  string
		wantElapsed time.Duration
	}{
		{"Seconds", `"Seconds":"{% $states.input.n * 10 %}"`, 30 * time.Second},
		{"literal Seconds", `"Seconds":4`, 4 * time.Second},
		{"no time", `"Seconds":"{% $states.input.n - 3 %}"`, 0},
		// A synctest bubble starts at midnight of 2000-01-01.
		{"Timestamp", `"Timestamp":"{% '2000-01-01T00:00:' & $string($states.input.n * 10) & 'Z' %}"`, 30 * time.Second},
		{"literal Timestamp", `"Timestamp":"2000-01-01T00:01:00Z"`, time.Minute},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				x := run(t, queryState(`"Type":"Wait",`+tt.giveFields+
					`,"Assign":{"v":"{% $states.input.n %}"},"Output":{"n":"{% $states.input.n %}"}`), `{"n":3}`, nil)
				<-x.Done()

				require.Equal(t, StatusSucceeded, x.Result().Status, deref(x.Result().Cause))
				require.Equal(t, tt.wantElapsed, time.Since(start))

				exited := x.History()[2].StateExitedEventDetails
				require.Equal(t, `{"n":3}`, *exited.Output)
				require.Equal(t, map[string]string{"v": "3"}, exited.AssignedVariables)
			})
		})
	}
}

func Test_JSONata_waitFails(t *testing.T) {
	x := run(t, queryState(`"Type":"Wait","Timestamp":"{% 'soon' %}"`), `{}`, nil)
	requireFailure(t, x, statesQueryEvalError, "An error occurred while executing the state 'S' (entered at the event "+
		"id #2). The Timestamp field cannot be parsed as an ISO-8601 extended offset date-time format string: soon")
	require.Equal(t, []string{
		linkStarted, "2<-0 WaitStateEntered", "3<-2 EvaluationFailed", "4<-3 ExecutionFailed",
	}, links(x))
	require.Equal(t, "Timestamp", *evaluationFailed(x)[0].Location)

	x = run(t, queryState(`"Type":"Wait","Seconds":"{% $nope %}"`), `{}`, nil)
	requireFailure(t, x, statesQueryEvalError, queryCause(nopeExpr, "Seconds", nothing))

	x = run(t, queryState(`"Type":"Wait","Seconds":"{% -1 %}"`), `{}`, nil)
	requireFailure(t, x, statesQueryEvalError, queryCause(`-1`, "Seconds", outOfRange("a non-negative integer", "-1")))

	x = run(t, queryState(`"Type":"Wait","Timestamp":"{% 1 %}"`), `{}`, nil)
	requireFailure(t, x, statesQueryEvalError, queryCause(`1`, "Timestamp", wrongType("string", "number", "1")))
}

func Test_JSONata_fail(t *testing.T) {
	fail := func(fields string) string {
		return `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Fail"` + fields + `}}}`
	}

	x := run(t, fail(`,"Error":"{% $states.input.e %}","Cause":"{% 'because ' & $states.input.a %}"`),
		`{"e":"Boom","a":1}`, nil)
	requireFailure(t, x, "Boom", "because 1")

	x = run(t, fail(`,"Error":"Lit"`), `{}`, nil)
	requireFailure(t, x, "Lit", "")

	x = run(t, fail(`,"Error":"{% $nope %}"`), `{}`, nil)
	requireFailure(t, x, statesQueryEvalError, queryCause(nopeExpr, "Error", nothing))
	require.Equal(t, failedEarly("FailStateEntered"), links(x))
}

// A task the execution no longer waits for ends while an expression of
// another branch runs, and an expression that ends the execution leaves no
// goroutine of it.
func Test_JSONata_taskAnswersWhileEvaluating(t *testing.T) {
	const branches = `{"StartAt":"P","States":{"P":{"Type":"Parallel","End":true,"Branches":[
		{"StartAt":"T","States":{"T":{` + testCall + `,"QueryLanguage":"JSONata","End":true,
			"Arguments":{"i":"{% $states.input.a %}"},"Output":"{% $states.result.i %}"}}},
		{"StartAt":"L","States":{"L":{"Type":"Pass","QueryLanguage":"JSONata","End":true,
			"Output":"{% $sum($map($range(1, 3000, 1), function($i){ $i })) %}"}}}]}}}`

	for range 20 {
		requireTask(t, branches, aOne, echo, `[1,4501500]`)
	}
}

// ctxHost is a fakeHost whose calls return once their context ends.
type ctxHost struct {
	fakeHost

	ended chan struct{}
}

func (h ctxHost) Call(ctx context.Context, _ *ServiceCall) (any, error) {
	<-ctx.Done()
	close(h.ended)

	return nil, context.Cause(ctx) //nolint:wrapcheck // the test does not look at it.
}

// A stop during an expression ends the calls of the other branches too: the
// bubble would not end with one that waits.
func Test_JSONata_stopEndsCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := ctxHost{ended: make(chan struct{})}
		x := startOn(t, `{"StartAt":"P","States":{"P":{"Type":"Parallel","End":true,"Branches":[
			{"StartAt":"T","States":{"T":{`+testCall+`,"End":true}}},`+runawayBody+`]}}}`, `{}`, h)

		awaitEvent(x, evPassEnter)
		require.True(t, x.Stop(nil, nil, time.Now()))
		<-x.Done()
		<-h.ended
	})
}

// Output reads the variables as they were when the state was entered, as
// AWS's guide says, and the state's own Assign is seen by the next one.
func Test_JSONata_outputReadsEntryVariables(t *testing.T) {
	const assignAndOutput = `"Assign":{"x":2},"Output":{"x":"{% $x %}"}`

	for name, state := range map[string]string{
		"Pass":     `"Type":"Pass","Next":"C",` + assignAndOutput,
		"Wait":     `"Type":"Wait","Seconds":0,"Next":"C",` + assignAndOutput,
		"Task":     testCall + `,"Next":"C",` + assignAndOutput,
		"Parallel": `"Type":"Parallel","Next":"C",` + twoBranches + `,` + assignAndOutput,
		"Map":      `"Type":"Map","Items":[1],"Next":"C",` + inline + `,` + assignAndOutput,
		"a Choice rule": `"Type":"Choice","Choices":[{"Condition":true,"Next":"C",` + assignAndOutput +
			`}]`,
		"a Catch": testCall + `,"Arguments":"{% $nope %}","Next":"C","Catch":[{"ErrorEquals":["States.ALL"],"Next":"C",` +
			assignAndOutput + `}]`,
	} {
		t.Run(name, func(t *testing.T) {
			requireTask(t, `{"QueryLanguage":"JSONata","StartAt":"A","States":{
				"A":{"Type":"Pass","Assign":{"x":1},"Next":"S"},"S":{`+state+`},
				"C":{"Type":"Pass","Output":"{% [$states.input.x, $x] %}","End":true}}}`, aOne, echo, `[1,2]`)
		})
	}
}

// An Output that fails after the state's work succeeded goes to its Retry,
// which does the work again, and to its Catch.
func Test_JSONata_outputRetriedAndCaught(t *testing.T) {
	const (
		output = `"Output":"{% $states.context.State.RetryCount = 1 ? 'again' : $nope %}"`
		retry  = `"Retry":[{"ErrorEquals":["States.QueryEvaluationError"],"IntervalSeconds":1,"MaxAttempts":1}]`
		caught = `"Catch":[{"ErrorEquals":["States.QueryEvaluationError"],"Next":"C","Output":"caught"}]`
	)

	for name, state := range map[string]string{
		"Task":     testCall,
		"Parallel": `"Type":"Parallel",` + twoBranches,
		"Map":      `"Type":"Map","Items":[1],` + inline,
	} {
		for handler, want := range map[string]string{retry: `"again"`, caught: `"caught"`} {
			t.Run(name+" "+want, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					requireTask(t, `{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{`+state+`,`+output+`,`+handler+
						`,"End":true},"C":{"Type":"Pass","End":true}}}`, aOne, echo, want)
				})
			})
		}
	}
}
