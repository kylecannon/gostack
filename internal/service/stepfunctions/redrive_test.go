package stepfunctions_test

import (
	"context"
	"math/rand/v2"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

const (
	opRedrive       = "RedriveExecution"
	kClientToken    = "clientToken"
	kRedriveDate    = "redriveDate"
	kRedriveCount   = "redriveCount"
	kRedriveStatus  = "redriveStatus"
	kRedriveReason  = "redriveStatusReason"
	kStopDate       = "stopDate"
	kStartDate      = "startDate"
	redrivable      = "REDRIVABLE"
	notRedrivable   = "NOT_REDRIVABLE"
	codeNotRedrive  = "ExecutionNotRedrivable"
	reasonRunning   = "Execution is RUNNING and cannot be redriven"
	reasonSucceeded = "Execution is SUCCEEDED and cannot be redriven"
	reasonDeleting  = "State machine is in DELETING status"
	tokenOne        = "one"
	failing         = `{"StartAt":"F","States":{"F":{"Type":"Fail","Error":"E","Cause":"c"}}}`
	evExecAborted   = "ExecutionAborted"
	day             = 24 * time.Hour
)

// activityMachine is a Pass, a task of the activity activityWork and a Pass, so
// that a test says how each attempt of the task ends.
const activityMachine = `{"StartAt":"A","States":{"A":{"Type":"Pass","Next":"T"},
	"T":{"Type":"Task","Resource":"` + activityPrefix + activityWork + `","Next":"B"},
	"B":{"Type":"Pass","End":true}}}`

// answerTask takes the next task of activityWork and ends it with op, one of
// the SendTask* operations.
func (l *local) answerTask(op string, body obj) {
	l.t.Helper()

	body[kTaskToken] = l.ok(opGetTask, obj{kActivityArn: activityPrefix + activityWork})[kTaskToken]
	l.ok(op, body)
	synctest.Wait()
}

// logged is what CreateStateMachine takes for a machine that logs its
// executions at level to a log group this makes.
func (l *local) logged(level string) obj {
	l.t.Helper()
	l.logs("CreateLogGroup", obj{kLogGroupName: logGroup})

	return obj{kLoggingConfiguration: obj{kLevel: level, kDestinations: []any{logDestination(logGroup)}}}
}

func (l *local) describe(exec string) map[string]any {
	l.t.Helper()

	return l.ok(opDescribeExec, obj{kExecutionArn: exec})
}

// date is a timestamp of a response, in seconds.
func date(t *testing.T, v any) float64 {
	t.Helper()

	f, ok := v.(float64)
	require.True(t, ok, "%v is not a timestamp", v)

	return f
}

// TestRedriveExecution redrives an execution twice. The first redrive fails
// again, and each member of the answers that a redrive changes is right before
// it, while it runs and after it.
func TestRedriveExecution(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		l.ok("CreateActivity", obj{kName: activityWork})

		machine := l.machine("m", activityMachine, nil)
		exec := l.start(machine, `{"in":1}`, nil)

		listed := func() map[string]any {
			items := list(t, l.ok(opListExec, obj{kStateMachineArn: machine}), kExecutions)
			require.Len(t, items, 1)

			return items[0]
		}

		start := date(t, l.describe(exec)[kStartDate])

		time.Sleep(time.Second)
		l.answerTask(opSendFailure, obj{kError: "E1", kCause: "c"})

		out := l.describe(exec)
		require.Equal(t, statusFailed, out[kStatus])
		require.Equal(t, "E1", out[kError])
		require.InDelta(t, 0, out[kRedriveCount], 0)
		require.Equal(t, redrivable, out[kRedriveStatus])
		require.NotContains(t, out, kRedriveReason)
		require.NotContains(t, out, kRedriveDate)
		require.NotContains(t, listed(), kRedriveCount)
		require.NotContains(t, listed(), kRedriveDate)

		time.Sleep(time.Second)

		answer := l.ok(opRedrive, obj{kExecutionArn: exec})
		require.InDelta(t, start+2, date(t, answer[kRedriveDate]), 1e-6)
		synctest.Wait()

		out = l.describe(exec)
		require.Equal(t, statusRunning, out[kStatus])
		require.InDelta(t, 1, out[kRedriveCount], 0)
		require.Equal(t, answer[kRedriveDate], out[kRedriveDate])
		require.Equal(t, notRedrivable, out[kRedriveStatus])
		require.Equal(t, reasonRunning, out[kRedriveReason])
		require.InDelta(t, start, date(t, out[kStartDate]), 0)

		for _, gone := range []string{kStopDate, kError, kCause, kOutput} {
			require.NotContains(t, out, gone)
		}

		require.Equal(t, answer[kRedriveDate], listed()[kRedriveDate])
		require.InDelta(t, 1, listed()[kRedriveCount], 0)
		require.NotContains(t, listed(), kStopDate)
		l.fail(opRedrive, obj{kExecutionArn: exec}, codeNotRedrive, reasonRunning)

		time.Sleep(time.Second)
		l.answerTask(opSendFailure, obj{kError: "E2"})

		out = l.describe(exec)
		require.Equal(t, statusFailed, out[kStatus])
		require.Equal(t, "E2", out[kError])
		require.InDelta(t, start+3, date(t, out[kStopDate]), 1e-6)
		require.Equal(t, redrivable, out[kRedriveStatus])

		answer = l.ok(opRedrive, obj{kExecutionArn: exec})
		synctest.Wait()
		l.answerTask(opSendSuccess, obj{kOutput: `{"out":2}`})

		out = l.describe(exec)
		require.Equal(t, statusDone, out[kStatus])
		require.JSONEq(t, `{"out":2}`, str(t, out[kOutput]))
		require.InDelta(t, 2, out[kRedriveCount], 0)
		require.Equal(t, answer[kRedriveDate], out[kRedriveDate])
		require.Equal(t, notRedrivable, out[kRedriveStatus])
		require.Equal(t, reasonSucceeded, out[kRedriveReason])
		require.NotContains(t, out, kError)

		require.Equal(t, "1 0 ExecutionStarted\n2 0 PassStateEntered\n3 2 PassStateExited\n4 3 TaskStateEntered\n"+
			"5 4 ActivityScheduled\n6 5 ActivityStarted\n7 6 ActivityFailed\n8 7 ExecutionFailed\n"+
			"9 8 ExecutionRedriven\n10 9 ActivityScheduled\n11 10 ActivityStarted\n12 11 ActivityFailed\n"+
			"13 12 ExecutionFailed\n14 13 ExecutionRedriven\n15 14 ActivityScheduled\n16 15 ActivityStarted\n"+
			"17 16 ActivitySucceeded\n18 17 TaskStateExited\n19 18 PassStateEntered\n20 19 PassStateExited\n"+
			"21 20 ExecutionSucceeded\n", l.chain(exec))

		events := list(t, l.ok(opHistory, obj{kExecutionArn: exec}), kEvents)
		require.Equal(t, map[string]any{kRedriveCount: 2.0}, events[13]["executionRedrivenEventDetails"])
	})
}

// TestRedriveExecutionRefusals refuses what AWS does, in its order, and
// DescribeExecution gives the same reason.
func TestRedriveExecutionRefusals(t *testing.T) {
	stopped := func(l *local, machine string) string {
		exec := l.start(machine, `{}`, nil)
		synctest.Wait()
		l.ok(opStop, obj{kExecutionArn: exec})

		return exec
	}

	tests := []struct {
		name string
		// prepare returns an execution, of the machine "m" for the definition.
		definition string
		prepare    func(l *local, machine string) string
		want       string
	}{
		{
			name: "the machine is gone, before all others", definition: waitHour, want: reasonDeleting,
			prepare: func(l *local, machine string) string {
				exec := l.start(machine, `{}`, nil)
				l.ok(opDelete, obj{kStateMachineArn: machine})

				return exec
			},
		},
		{
			name: "the machine was made again", definition: waitHour, want: reasonDeleting,
			prepare: func(l *local, machine string) string {
				exec := stopped(l, machine)
				l.ok(opDelete, obj{kStateMachineArn: machine})
				require.Equal(l.t, machine, l.machine("m", waitHour, nil))

				return exec
			},
		},
		{
			name: "it runs", definition: waitHour, want: reasonRunning,
			prepare: func(l *local, machine string) string { return l.start(machine, `{}`, nil) },
		},
		{
			name: "it succeeded, more than 14 days ago", definition: passResult, want: reasonSucceeded,
			prepare: func(l *local, machine string) string {
				exec := l.ended(machine, `{}`)
				time.Sleep(15 * day)

				return exec
			},
		},
		{
			name: "its history is full, more than 14 days ago", want: "Execution history event limit exceeded",
			definition: `{"StartAt":"P","States":{"P":{"Type":"Pass","Next":"P"}}}`,
			prepare: func(l *local, machine string) string {
				exec := l.start(machine, `{}`, nil)
				synctest.Wait()
				time.Sleep(15 * day)

				return exec
			},
		},
		{
			name: "it started a year ago", want: "Execution has exceeded the max execution time",
			definition: `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":99999999,"End":true}}}`,
			prepare: func(l *local, machine string) string {
				exec := l.start(machine, `{}`, nil)
				// 2000 is a leap year.
				time.Sleep(366*day - time.Second)
				l.ok(opStop, obj{kExecutionArn: exec})
				require.Equal(l.t, redrivable, l.describe(exec)[kRedriveStatus])
				time.Sleep(time.Second)

				return exec
			},
		},
		{
			name: "it started a year ago, and ended more than 14 days ago",
			want: "Execution has exceeded the max execution time", definition: waitHour,
			prepare: func(l *local, machine string) string {
				exec := stopped(l, machine)
				time.Sleep(366 * day)

				return exec
			},
		},
		{
			name: "it ended more than 14 days ago", definition: waitHour, want: "Execution redrivable period exceeded",
			prepare: func(l *local, machine string) string {
				exec := stopped(l, machine)
				time.Sleep(14 * day)
				require.Equal(l.t, redrivable, l.describe(exec)[kRedriveStatus])
				time.Sleep(time.Nanosecond)

				return exec
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := stepfunctions.New(nil)
				l := &local{t: t, h: handlerFor(t, p, nil)}
				exec := tt.prepare(l, l.machine("m", tt.definition, nil))
				synctest.Wait()

				before := l.chain(exec)

				l.fail(opRedrive, obj{kExecutionArn: exec}, codeNotRedrive, tt.want)

				out := l.describe(exec)
				require.Equal(t, notRedrivable, out[kRedriveStatus])
				require.Equal(t, tt.want, out[kRedriveReason])
				require.Equal(t, before, l.chain(exec))

				p.Close(t.Context())
			})
		})
	}
}

// TestRedriveExecutionArguments refuses an ARN as the other operations on an
// execution do, and a client token that is not one.
func TestRedriveExecutionArguments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		exec := l.start(l.machine("m", failing, nil), `{}`, nil)
		l.start(l.machine("x", failing, obj{kType: express}), `{}`, nil)
		synctest.Wait()

		const (
			expressRun = "arn:aws:states:us-east-1:000000000000:express:x:a:b"
			missing    = "arn:aws:states:us-east-1:000000000000:execution:m:none"
		)

		for _, op := range []string{opRedrive, opStop} {
			l.fail(op, obj{kExecutionArn: "nonsense"}, "InvalidArn", "Invalid Arn: 'Invalid ARN prefix: nonsense'")
			l.fail(op, obj{kExecutionArn: missing}, "ExecutionDoesNotExist", "Execution Does Not Exist: '"+missing+"'")
			l.fail(op, obj{kExecutionArn: expressRun}, "InvalidArn",
				"Invalid Arn: 'Resource type not valid in this context: express'")
		}

		const (
			problem = "' at 'clientToken' failed to satisfy constraint: Member must "
			pattern = "satisfy regular expression pattern: [!-~]+"
		)

		long := strings.Repeat("t", 65)

		for token, want := range map[string]string{
			"": "2 validation errors detected: Value '" + problem + "have length greater than or equal to 1; Value '" +
				problem + pattern,
			long:    "1 validation error detected: Value '" + long + problem + "have length less than or equal to 64",
			"a b":   "1 validation error detected: Value 'a b" + problem + pattern,
			"é":     "1 validation error detected: Value 'é" + problem + pattern,
			"one\n": "1 validation error detected: Value 'one\n" + problem + pattern,
		} {
			l.fail(opRedrive, obj{kExecutionArn: exec, kClientToken: token}, codeValidation, want)
		}

		require.InDelta(t, 0, l.describe(exec)[kRedriveCount], 0)
		l.ok(opRedrive, obj{kExecutionArn: exec, kClientToken: long[:64]})
	})
}

// TestRedriveExecutionClientToken answers a client token that redrove the
// execution already with the date it did, whatever state the execution is in,
// until 15 minutes have passed or ten others came after it.
func TestRedriveExecutionClientToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		machine := l.machine("m", failing, nil)
		exec, other := l.start(machine, `{}`, nil), l.start(machine, `{}`, nil)
		synctest.Wait()

		redrive := func(exec, token string) any {
			out := l.ok(opRedrive, obj{kExecutionArn: exec, kClientToken: token})
			synctest.Wait()

			return out[kRedriveDate]
		}

		count := func(want int) {
			t.Helper()
			require.InDelta(t, want, l.describe(exec)[kRedriveCount], 0)
		}

		first := redrive(exec, tokenOne)
		time.Sleep(time.Second)
		require.Equal(t, first, redrive(exec, tokenOne))
		count(1)

		// Case counts, and another execution knows nothing of the token.
		require.NotEqual(t, first, redrive(exec, "ONE"))
		count(2)
		require.NotEqual(t, first, redrive(other, tokenOne))

		// The machine is gone, which does not matter to a token.
		l.ok(opDelete, obj{kStateMachineArn: machine})
		require.Equal(t, first, redrive(exec, tokenOne))
		l.fail(opRedrive, obj{kExecutionArn: exec, kClientToken: "two"}, codeNotRedrive, reasonDeleting)
	})

	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		exec := l.start(l.machine("m", failing, nil), `{}`, nil)
		synctest.Wait()

		redrive := func(token string) any {
			out := l.ok(opRedrive, obj{kExecutionArn: exec, kClientToken: token})
			synctest.Wait()

			return out[kRedriveDate]
		}

		first := redrive(tokenOne)
		time.Sleep(15*time.Minute - time.Nanosecond)
		require.Equal(t, first, redrive(tokenOne))
		time.Sleep(time.Nanosecond)

		second := redrive(tokenOne)
		require.NotEqual(t, first, second)
		time.Sleep(time.Second)
		require.Equal(t, second, redrive(tokenOne), "the token counts from its last redrive")

		for i := range 9 {
			redrive(strconv.Itoa(i))
		}

		require.Equal(t, second, redrive(tokenOne), "the tenth token before the last")
		redrive("ten")
		require.NotEqual(t, second, redrive(tokenOne))
		require.InDelta(t, 2+9+1+1, l.describe(exec)[kRedriveCount], 0)
	})
}

// TestRedriveExecutionDistributedMap answers 501 for an execution that ended in
// a distributed Map and leaves it as it was.
func TestRedriveExecutionDistributedMap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		exec := l.start(l.machine("m", `{"StartAt":"D","States":{"D":{"Type":"Map","ItemProcessor":{
			"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"F","States":{
			"F":{"Type":"Fail"}}},"End":true}}}`, nil), `[1]`, nil)
		synctest.Wait()

		before := l.chain(exec)

		status, out := l.call(targetSFN, opRedrive, obj{kExecutionArn: exec, kClientToken: tokenOne})
		require.Equal(t, http.StatusNotImplemented, status)
		require.Contains(t, out[kMessage], "RedriveExecution of a distributed Map")
		require.Equal(t, before, l.chain(exec))

		described := l.describe(exec)
		require.Equal(t, statusFailed, described[kStatus])
		require.InDelta(t, 0, described[kRedriveCount], 0)
		require.Equal(t, redrivable, described[kRedriveStatus])
	})
}

// TestRedriveExecutionMapRuns: the map run of a distributed Map that succeeded
// before a redrive is the execution's after it, and is not run again. A redrive
// leaves an execution where it was in the list.
func TestRedriveExecutionMapRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		machine := l.machine("m", `{"StartAt":"D","States":{"D":{"Type":"Map","ItemProcessor":{
			"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"P","States":{
			"P":{"Type":"Pass","End":true}}},"Next":"F"},"F":{"Type":"Fail"}}}`, nil)
		exec := l.start(machine, `[1,2]`, nil)

		time.Sleep(time.Second)

		later := l.start(machine, `[]`, nil)

		synctest.Wait()

		runs := func() []map[string]any { return list(t, l.ok(opListMapRuns, obj{kExecutionArn: exec}), kMapRuns) }
		before := runs()
		require.Len(t, before, 1)

		described := l.ok(opDescribeMapRun, obj{kMapRunArn: before[0][kMapRunArn]})
		require.Equal(t, statusDone, described[kStatus])

		l.ok(opRedrive, obj{kExecutionArn: exec})
		synctest.Wait()

		require.Equal(t, statusFailed, l.describe(exec)[kStatus])
		require.InDelta(t, 1, l.describe(exec)[kRedriveCount], 0)
		require.Equal(t, before, runs())
		require.Equal(t, described, l.ok(opDescribeMapRun, obj{kMapRunArn: before[0][kMapRunArn]}))

		listed := list(t, l.ok(opListExec, obj{kStateMachineArn: machine}), kExecutions)
		require.Len(t, listed, 2)
		require.Equal(t, later, listed[0][kExecutionArn])
		require.Equal(t, exec, listed[1][kExecutionArn])
	})
}

// TestConcurrentMapRunsAndRedrives reads and updates the map run of an
// execution while redrives replace the run that made it.
func TestConcurrentMapRunsAndRedrives(t *testing.T) {
	l := newLocal(t)
	exec := l.start(l.machine("m", `{"StartAt":"D","States":{"D":{"Type":"Map","ItemProcessor":{
		"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"P","States":{
		"P":{"Type":"Pass","End":true}}},"Next":"F"},"F":{"Type":"Fail"}}}`, nil), `[1,2]`, nil)

	var arn any

	require.Eventually(t, func() bool {
		if l.describe(exec)[kStatus] != statusFailed {
			return false
		}

		arn = list(t, l.ok(opListMapRuns, obj{kExecutionArn: exec}), kMapRuns)[0][kMapRunArn]

		return true
	}, 10*time.Second, time.Millisecond)

	want := l.ok(opDescribeMapRun, obj{kMapRunArn: arn})

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			for range 50 {
				l.call(targetSFN, opRedrive, obj{kExecutionArn: exec})
				l.call(targetSFN, opUpdateMapRun, obj{kMapRunArn: arn, kMaxConcurrency: 7})

				status, out := l.call(targetSFN, opListMapRuns, obj{kExecutionArn: exec})
				if status != http.StatusOK || len(list(t, out, kMapRuns)) != 1 {
					t.Errorf("ListMapRuns answered %d: %v", status, out)
				}
			}
		})
	}

	wg.Wait()

	require.Equal(t, want[kStatus], l.ok(opDescribeMapRun, obj{kMapRunArn: arn})[kStatus])
	require.Positive(t, l.describe(exec)[kRedriveCount])
}

// TestRedriveExecutionHistoryToken goes on with a page token from before a
// redrive after it, in both orders.
func TestRedriveExecutionHistoryToken(t *testing.T) {
	// failed are the events of failing, and each redrive adds as many.
	const failed = 3

	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		exec := l.start(l.machine("m", failing, nil), `{}`, nil)
		synctest.Wait()

		_, forward := l.pageOf(exec, obj{kMaxResults: 2})
		_, back := l.pageOf(exec, obj{kMaxResults: 2, kReverseOrder: true})

		l.ok(opRedrive, obj{kExecutionArn: exec})
		synctest.Wait()

		page, next := l.pageOf(exec, obj{kMaxResults: 2, kNextToken: forward})
		require.Equal(t, ids(3, 4), page)
		page, next = l.pageOf(exec, obj{kMaxResults: 2, kNextToken: next})
		require.Equal(t, ids(5, 2*failed), page)
		require.Empty(t, next)

		page, next = l.pageOf(exec, obj{kMaxResults: 2, kNextToken: back, kReverseOrder: true})
		require.Equal(t, []int{1}, page)
		require.Empty(t, next)
	})
}

// TestRedriveExecutionLog writes the events of a redrive to the log after those
// before it, each once.
func TestRedriveExecutionLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		machine := l.machine("m", failing, l.logged(levelAll))
		exec := l.start(machine, `{}`, nil)
		synctest.Wait()

		for range 2 {
			l.ok(opRedrive, obj{kExecutionArn: exec})
			synctest.Wait()
		}

		records := l.records(machine)
		events := list(t, l.ok(opHistory, obj{kExecutionArn: exec}), kEvents)
		require.Len(t, records, 3+2*3)
		require.Len(t, events, len(records))

		for i, r := range records {
			require.Equal(t, jsonNumber(events[i]["id"]), r.ID)
			require.Equal(t, events[i][kType], r.Type)
		}

		require.InDelta(t, 2, records[6].Details[kRedriveCount], 0)
	})
}

// TestRedriveExecutionNames: a redriven execution is the execution of its name,
// as one that runs for the first time is.
func TestRedriveExecutionNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		machine := l.machine("w", waitHour, nil)
		exec := l.start(machine, `{}`, obj{kName: runName})
		synctest.Wait()

		again := obj{kStateMachineArn: machine, kInput: `{}`, kName: runName}

		l.ok(opStop, obj{kExecutionArn: exec})
		l.fail(opStart, again, "ExecutionAlreadyExists", "")
		l.ok(opRedrive, obj{kExecutionArn: exec})
		require.Equal(t, exec, l.ok(opStart, again)[kExecutionArn])

		// A stop that comes before the first turn of a run waits for it.
		l.ok(opStop, obj{kExecutionArn: exec})
		synctest.Wait()
		require.Equal(t, statusAborted, l.describe(exec)[kStatus])
	})
}

// TestRedriveExecutionStops stops the run that a redrive put in the place of the
// first when the State is reset and when the service closes. Deleting the
// machine stops no execution, redriven or not, as on LocalStack.
func TestRedriveExecutionStops(t *testing.T) {
	tests := []struct {
		name string
		stop func(p *stepfunctions.Provider, l *local, machine string)
		want string
	}{
		{
			"reset", func(p *stepfunctions.Provider, _ *local, _ string) { p.Reset("", "") },
			evExecAborted,
		},
		{
			"close", func(p *stepfunctions.Provider, l *local, _ string) { p.Close(l.t.Context()) },
			evExecAborted,
		},
		{
			"delete the machine", func(_ *stepfunctions.Provider, l *local, machine string) {
				l.ok(opDelete, obj{kStateMachineArn: machine})
				time.Sleep(time.Hour)
			},
			evExecSucceeded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := stepfunctions.New(nil)
				l := &local{t: t, h: handlerFor(t, p, nil)}
				machine := l.machine("m", waitHour, l.logged(levelAll))
				exec := l.start(machine, `{}`, nil)
				synctest.Wait()
				l.ok(opStop, obj{kExecutionArn: exec})
				l.ok(opRedrive, obj{kExecutionArn: exec})
				synctest.Wait()

				tt.stop(p, l, machine)
				synctest.Wait()

				records := l.records(machine)
				require.Equal(t, "ExecutionRedriven", records[3].Type)
				require.Equal(t, tt.want, records[len(records)-1].Type)
				require.Greater(t, len(records), 4)
			})
		})
	}
}

// blockLogs makes the calls p makes of other services wait until release is
// closed.
func blockLogs(p *stepfunctions.Provider, l *local) (release chan struct{}) {
	release = make(chan struct{})

	p.Registration().Bind(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		l.h.ServeHTTP(w, r)
	}))

	return release
}

// TestRedriveExecutionWaitsForTheLog: a redrive waits until the run that ended
// has handed its last events to the log, and gives up with its caller, a reset
// or Close, with nothing changed.
func TestRedriveExecutionWaitsForTheLog(t *testing.T) {
	tests := []struct {
		name string
		// meanwhile happens while the redrive waits.
		meanwhile func(p *stepfunctions.Provider, l *local, machine string, cancel context.CancelFunc)
		// released is set when the redrive answers only once the log has.
		released bool
		want     int
		wantCode string
		// count is how many redrives the execution has had, -1 when it is gone.
		count int
	}{
		{
			"the log answers",
			func(*stepfunctions.Provider, *local, string, context.CancelFunc) {},
			true, http.StatusOK, "", 1,
		},
		{
			"the caller goes away",
			func(_ *stepfunctions.Provider, _ *local, _ string, cancel context.CancelFunc) { cancel() },
			false, http.StatusInternalServerError, "InternalError", 0,
		},
		{
			"shutdown",
			func(p *stepfunctions.Provider, _ *local, _ string, _ context.CancelFunc) { p.Shutdown() },
			false, http.StatusInternalServerError, "InternalError", 0,
		},
		{
			"the machine goes",
			func(_ *stepfunctions.Provider, l *local, machine string, _ context.CancelFunc) {
				l.ok(opDelete, obj{kStateMachineArn: machine})
			},
			true, http.StatusBadRequest, codeNotRedrive, 0,
		},
		{
			"a reset",
			func(p *stepfunctions.Provider, l *local, machine string, _ context.CancelFunc) {
				// It empties the State and then waits for the log too, on a lock,
				// which synctest.Wait does not take for waiting.
				go p.Reset("", "")

				for {
					status, _ := l.call(targetSFN, opDescribe, obj{kStateMachineArn: machine})
					if status != http.StatusOK {
						return
					}

					runtime.Gosched()
				}
			},
			true, http.StatusBadRequest, "ExecutionDoesNotExist", -1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := stepfunctions.New(nil)
				l := &local{t: t, h: handlerFor(t, p, nil)}
				machine := l.machine("m", waitHour, l.logged(levelError))
				exec := l.start(machine, `{}`, nil)
				synctest.Wait()

				release := blockLogs(p, l)

				go l.ok(opStop, obj{kExecutionArn: exec})

				synctest.Wait()
				require.Equal(t, statusAborted, l.describe(exec)[kStatus])

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				var (
					status int
					code   string
				)

				answered := make(chan struct{}, 1)

				go func() {
					var out map[string]any

					status, out = l.callContext(ctx, targetSFN, opRedrive, obj{kExecutionArn: exec})
					code, _ = out["__type"].(string)
					answered <- struct{}{}
				}()

				synctest.Wait()
				require.Empty(t, answered)
				tt.meanwhile(p, l, machine, cancel)

				if tt.released {
					require.Empty(t, answered)
					close(release)
					<-answered
				} else {
					<-answered
					close(release)
				}

				require.Equal(t, tt.want, status)
				require.Equal(t, tt.wantCode, code)
				synctest.Wait()

				if tt.count >= 0 {
					require.InDelta(t, tt.count, l.describe(exec)[kRedriveCount], 0)
				}

				p.Close(t.Context())
			})
		})
	}
}

// TestRedriveExecutionAfterAnUpdate updates the machine of an execution that
// failed. It is the same machine still, and the redrive goes on with the
// definition the execution started with, whatever the execution was started by.
func TestRedriveExecutionAfterAnUpdate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		l.ok("CreateActivity", obj{kName: activityWork})

		machine := l.machine("m", activityMachine, nil)
		version := str(t, l.ok(opPublish, obj{kStateMachineArn: machine})[kStateMachineVersionArn])
		alias := str(t, l.ok(opCreateAlias, obj{kName: "live", kRoutingConfiguration: []any{
			obj{kStateMachineVersionArn: version, kWeight: 100},
		}})[kStateMachineAliasArn])

		starters := []string{machine, version, alias}
		executions := make([]string, 0, len(starters))

		for _, by := range starters {
			executions = append(executions, l.start(by, `{}`, nil))

			synctest.Wait()
			l.answerTask(opSendFailure, obj{kError: "E1"})
		}

		l.ok(opUpdate, obj{kStateMachineArn: machine, kDefinition: waitHour})

		for _, exec := range executions {
			require.Equal(t, redrivable, l.describe(exec)[kRedriveStatus])
			l.ok(opRedrive, obj{kExecutionArn: exec})
			synctest.Wait()
			l.answerTask(opSendSuccess, obj{kOutput: `{"out":1}`})

			out := l.describe(exec)
			require.Equal(t, statusDone, out[kStatus])
			require.JSONEq(t, `{"out":1}`, str(t, out[kOutput]))
		}
	})
}

// TestRedriveExecutionOfASyncChild has .sync tasks wait for an execution. What
// they hand on tells of redrives once the child had one: here a redrive between
// two looks of the parent at it, which so never sees that the child failed.
func TestRedriveExecutionOfASyncChild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := stepfunctions.New(nil)
		l := &local{t: t, h: handlerFor(t, p, nil)}
		l.ok("CreateActivity", obj{kName: activityWork})

		child := l.machine("child", activityMachine, nil)
		parent := l.machine("parent", oneTask("arn:aws:states:::states:startExecution.sync",
			`{"StateMachineArn":"`+child+`","Name.$":"$.name","Input":{}}`), nil)

		exec := l.start(parent, `{"name":"fails"}`, nil)

		time.Sleep(100 * time.Millisecond)
		l.answerTask(opSendFailure, obj{kError: "E1"})
		time.Sleep(time.Second)

		out := l.describe(exec)
		require.Equal(t, statusFailed, out[kStatus])

		cause := decode(t, str(t, out[kCause]))
		require.Equal(t, statusFailed, cause["Status"])

		for _, name := range []string{"RedriveCount", "RedriveStatus", "RedriveStatusReason", "RedriveDate"} {
			require.NotContains(t, cause, name)
		}

		exec = l.start(parent, `{"name":"redriven"}`, nil)

		time.Sleep(100 * time.Millisecond)
		l.answerTask(opSendFailure, obj{kError: "E1"})
		l.ok(opRedrive, obj{kExecutionArn: execPrefix + "child:redriven"})
		synctest.Wait()
		l.answerTask(opSendSuccess, obj{kOutput: `1`})
		time.Sleep(time.Second)

		out = l.describe(exec)
		require.Equal(t, statusDone, out[kStatus], "%v", out)

		output := decode(t, str(t, out[kOutput]))
		require.InDelta(t, 1, output["RedriveCount"], 0)
		require.Equal(t, notRedrivable, output["RedriveStatus"])
		require.Equal(t, reasonSucceeded, output["RedriveStatusReason"])
		require.Contains(t, output, "RedriveDate")

		p.Close(t.Context())
	})
}

// TestRedriveExecutionOnce has many callers wait to redrive an execution whose
// last events are on their way to the log. One gets to, whatever has become of
// its run by the time the others look again, and with one client token among
// them they all get its answer.
func TestRedriveExecutionOnce(t *testing.T) {
	const callers = 8

	for _, token := range []string{"", tokenOne} {
		for _, definition := range []string{waitHour, activityMachine} {
			synctest.Test(t, func(t *testing.T) {
				p := stepfunctions.New(nil)
				l := &local{t: t, h: handlerFor(t, p, nil)}
				l.ok("CreateActivity", obj{kName: activityWork})

				exec := l.start(l.machine("m", definition, l.logged(levelError)), `{}`, nil)
				synctest.Wait()

				release := blockLogs(p, l)

				go l.ok(opStop, obj{kExecutionArn: exec})

				synctest.Wait()

				body := obj{kExecutionArn: exec}
				if token != "" {
					body[kClientToken] = token
				}

				var (
					wg    sync.WaitGroup
					mu    sync.Mutex
					dates []any
				)

				for range callers {
					wg.Go(func() {
						status, out := l.call(targetSFN, opRedrive, body)
						if status != http.StatusOK {
							require.Equal(t, codeNotRedrive, out["__type"])
							require.Equal(t, reasonRunning, out[kMessage])

							return
						}

						mu.Lock()
						defer mu.Unlock()

						dates = append(dates, out[kRedriveDate])
					})
				}

				synctest.Wait()
				close(release)
				wg.Wait()

				if token == "" {
					require.Len(t, dates, 1)
				} else {
					require.Len(t, dates, callers)
					require.Len(t, slices.Compact(dates), 1)
				}

				require.InDelta(t, 1, l.describe(exec)[kRedriveCount], 0)
				p.Close(t.Context())
			})
		}
	}
}

// TestConcurrentRedrives redrives executions while others stop, redrive, read
// and list them, and Reset empties the State, with Close at the end. The lock
// order is that of TestConcurrentExecutions: RedriveExecution waits for the run
// that ended holding no lock, and takes the State's lock and then the run's.
//
// Every history must be whole: its ids go up by one, and it has one
// ExecutionRedriven for each redrive that succeeded, between two ends.
// synctest.Test returning is the leak proof: no goroutine of a run outlives
// Close. Run it under -race with -count.
func TestConcurrentRedrives(t *testing.T) {
	const (
		workers    = 6
		rounds     = 12
		executions = 4
		// parallel holds a Map, a Wait and a branch that fails when its time is up.
		parallel = `{"StartAt":"P","States":{"P":{"Type":"Parallel","End":true,"Assign":{"v":1},"Branches":[
			{"StartAt":"M","States":{"M":{"Type":"Map","ItemsPath":"$.items","MaxConcurrency":2,"End":true,"ItemProcessor":{
				"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":1,"End":true}}}}}},
			{"StartAt":"X","States":{"X":{"Type":"Wait","Seconds":2,"Next":"F"},"F":{"Type":"Fail"}}}]}}}`
	)

	for _, resets := range []int{0, 2} {
		synctest.Test(t, func(t *testing.T) {
			p := stepfunctions.New(nil)
			r := &redriver{local: &local{t: t, h: handlerFor(t, p, nil)}, redrives: map[string]int{}}
			machine := r.machine("m", parallel, nil)

			var wg sync.WaitGroup

			arns := make([]string, executions)
			for i := range arns {
				arns[i] = r.start(machine, `{"items":[1,2,3]}`, nil)
			}

			for range workers {
				wg.Go(func() {
					for range rounds {
						exec := arns[rand.IntN(executions)]
						for _, op := range []string{opRedrive, opStop, opDescribeExec, opHistory, opRedrive} {
							r.send(op, exec)
						}

						r.call(targetSFN, opListExec, obj{kStateMachineArn: machine})
						time.Sleep(time.Duration(rand.IntN(700)) * time.Millisecond)
					}
				})
			}

			for range resets {
				wg.Go(func() {
					time.Sleep(time.Duration(rand.IntN(4000)) * time.Millisecond)
					p.Reset("", "")
				})
			}

			wg.Wait()

			// Close comes while redrives go on.
			for _, exec := range arns {
				wg.Go(func() {
					r.send(opStop, exec)
					r.send(opRedrive, exec)
				})
			}

			p.Close(t.Context())
			wg.Wait()
			synctest.Wait()

			if resets == 0 {
				r.check(arns)
			}
		})
	}
}

// redriver counts the redrives of each execution that succeeded.
type redriver struct {
	*local

	mu       sync.Mutex
	redrives map[string]int
}

// send sends op for exec, which answers 400 when the execution is gone or a
// redrive refused, and 500 to a redrive that Close was faster than.
func (r *redriver) send(op, exec string) {
	status, out := r.call(targetSFN, op, obj{kExecutionArn: exec})

	switch {
	case status == http.StatusInternalServerError && op == opRedrive:
		require.Equal(r.t, "the service is shutting down", out[kMessage])
	case status != http.StatusOK:
		require.Equal(r.t, http.StatusBadRequest, status, "%s: %v", op, out)
	case op == opRedrive:
		r.mu.Lock()
		defer r.mu.Unlock()

		r.redrives[exec]++
	default:
	}
}

// check checks that each execution has ended with a whole history.
func (r *redriver) check(arns []string) {
	r.t.Helper()

	for _, exec := range arns {
		out := r.describe(exec)
		require.NotEqual(r.t, statusRunning, out[kStatus], "a run outlived Close")
		require.InDelta(r.t, r.redrives[exec], out[kRedriveCount], 0)
		wholeHistory(r.t, r.local, exec, r.redrives[exec])
	}
}

// wholeHistory checks the history of an execution that was redriven a number of
// times and has ended.
func wholeHistory(t *testing.T, l *local, exec string, redrives int) {
	t.Helper()

	ends, count := 0, 0

	for i, ev := range list(t, l.ok(opHistory, obj{kExecutionArn: exec}), kEvents) {
		require.InDelta(t, i+1, ev["id"], 0)

		switch ev[kType] {
		case "ExecutionFailed", evExecAborted:
			ends++
		case "ExecutionRedriven":
			count++
			require.Equal(t, count, ends, "a redrive follows an end")
		default:
			require.Equal(t, count, ends, "event %d comes after the end", i+1)
		}
	}

	require.Equal(t, redrives, count)
	require.Equal(t, redrives+1, ends)
}
