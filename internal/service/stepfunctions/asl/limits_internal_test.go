package asl

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// spinGuard is how long a test waits for work that, unfixed, never ends. It
// guards against a hang and bounds nothing the test asserts.
const spinGuard = 30 * time.Second

// runHost starts definition with input on host and waits, in real time, for
// it to end: the runs here spin when a limit is missing, and a spinning run
// never lets a synctest bubble's clock move.
func runHost(t *testing.T, definition, input string, host Host) *Execution {
	t.Helper()

	x := startOn(t, definition, input, host)

	select {
	case <-x.Done():
	case <-time.After(spinGuard):
		t.Fatal("the execution did not end")
	}

	return x
}

// alwaysFails is a Task that fails every call with error E.
func alwaysFails(*TaskCall) (any, *Failure) {
	return nil, &Failure{Event: evTaskFailed, Name: new("E"), Cause: new("attempt failed")}
}

// Test_historyLimit ends a run that would never end at AWS's quota of 25,000
// events: the event that would pass it fails the execution instead.
func Test_historyLimit(t *testing.T) {
	tests := []struct {
		name       string
		giveDef    string
		giveJitter bool
	}{
		{name: "a Pass state that loops", giveDef: `{"StartAt":"P","States":{"P":{"Type":"Pass","Next":"P"}}}`},
		{
			// FULL jitter can draw a delay of 0: every retry runs at once.
			name: "a retry that never waits", giveJitter: true,
			giveDef: `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true,
				"Retry":[{"ErrorEquals":["States.ALL"],"MaxAttempts":99999999,"JitterStrategy":"FULL"}]}}}`,
		},
		{
			name: "a loop inside a Parallel branch",
			giveDef: `{"StartAt":"Par","States":{"Par":{"Type":"Parallel","End":true,"Branches":[
				{"StartAt":"P","States":{"P":{"Type":"Pass","Next":"P"}}}]}}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.giveJitter {
				drawn := randFloat
				randFloat = func() float64 { return 0 }

				t.Cleanup(func() { randFloat = drawn })
			}

			x := runHost(t, tt.giveDef, `{}`, fakeHost{task: alwaysFails})

			r := x.Result()
			require.Equal(t, StatusFailed, r.Status)
			require.Equal(t, statesRuntime, *r.Error)
			require.Equal(t, historyFullCause, *r.Cause)

			history := x.History()
			require.Len(t, history, historyLimit)
			require.Equal(t, evExecutionFailed, *history[len(history)-1].Type)
		})
	}
}

// Test_historyLimitOfAnItem fails a distributed Map item whose own events,
// which the history leaves out, reach the quota: the run's history stays
// short, and the item counts as failed.
func Test_historyLimitOfAnItem(t *testing.T) {
	x := runHost(t, distributedMap(`"ToleratedFailureCount":1,`, `"P":{"Type":"Pass","Next":"P"}`), `[1]`,
		fakeHost{})

	r := x.Result()
	require.Equal(t, StatusSucceeded, r.Status)
	require.Equal(t, `[null]`, Compact(r.Output))
	require.Equal(t, MapRunCounts{Failed: 1, Total: 1}, x.MapRuns()[0].Items)
	require.Len(t, x.History(), 8)
}

// Test_cancelledMapRunsNoMore stops handing out the items of a Map state in
// a Parallel branch the other branch's failure cancelled: the work it queued
// before then must not run, nor record events after ExecutionFailed.
func Test_cancelledMapRunsNoMore(t *testing.T) {
	const definition = `{"StartAt":"Par","States":{"Par":{"Type":"Parallel","End":true,"Branches":[
		{"StartAt":"M","States":{"M":{"Type":"Map","End":true,"MaxConcurrency":1,
			"ItemProcessor":{"ProcessorConfig":{"Mode":"INLINE"},
			"StartAt":"I","States":{"I":{"Type":"Pass","End":true}}}}}},
		{"StartAt":"F","States":{"F":{"Type":"Fail","Error":"E"}}}]}}}`

	items := make([]any, 400)
	for i := range items {
		items[i] = int64(i)
	}

	x := runHost(t, definition, Compact(items), fakeHost{})

	require.Equal(t, StatusFailed, x.Result().Status)

	types := eventTypes(x)
	require.Equal(t, evExecutionFailed, types[len(types)-1])
	require.NotContains(t, types[:len(types)-1], evExecutionFailed)
}

// Test_retryAfterStop ends a state whose retry a stop woke without another
// attempt.
func Test_retryAfterStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const definition = `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true,
			"Retry":[{"ErrorEquals":["States.ALL"],"IntervalSeconds":3600,"MaxAttempts":3}]}}}`

		calls := 0
		x := run(t, definition, `{}`, func(c *TaskCall) (any, *Failure) {
			calls++

			return alwaysFails(c)
		})
		synctest.Wait()

		require.True(t, x.Stop(nil, nil, time.Now()))
		<-x.Done()

		require.Equal(t, StatusAborted, x.Result().Status)
		require.Equal(t, 1, calls)
	})
}

// Test_longWaits parks a Wait or a timeout whose seconds overflow a
// time.Duration for the longest duration there is, never for none.
func Test_longWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		x := run(t, `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":9223372037,"End":true}}}`, `{}`, nil)
		synctest.Wait()

		require.Equal(t, StatusRunning, x.Result().Status)
		require.True(t, x.Stop(nil, nil, time.Now()))
		<-x.Done()
	})

	synctest.Test(t, func(t *testing.T) {
		x := run(t, `{"TimeoutSeconds":9223372037,"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":1,"End":true}}}`,
			`{}`, nil)
		<-x.Done()

		require.Equal(t, StatusSucceeded, x.Result().Status)
	})
}

// Test_arrayRangeBounds makes States.ArrayRange's count with integers that
// do not overflow: an int64 sum past the last value would wrap and never
// reach it.
func Test_arrayRangeBounds(t *testing.T) {
	tests := []struct {
		name    string
		give    []any
		want    any
		wantErr string
	}{
		{
			name: "one value near the int64 limit",
			give: []any{int64(9223372036854774784), int64(9223372036854774784), int64(4611686018427387904)},
			want: []any{int64(9223372036854774784)},
		},
		{
			name:    "a span wider than int64",
			give:    []any{int64(-9223372036854775808), int64(9223372036854775807), int64(1)},
			wantErr: "Arrays cannot contain more than 1000 items, size: 18446744073709551616.",
		},
		{name: "floats round to even", give: []any{0.5, 2.5, 1.0}, want: []any{int64(0), int64(1), int64(2)}},
		{name: "empty", give: []any{int64(3), int64(1), int64(1)}, want: []any{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			type result struct {
				v   any
				err error
			}

			done := make(chan result, 1)

			go func() {
				v, err := intrinsicArrayRange("States.ArrayRange", tt.give)
				done <- result{v, err}
			}()

			select {
			case r := <-done:
				if tt.wantErr != "" {
					pe, ok := errors.AsType[*pyError](r.err)
					require.True(t, ok, "%v", r.err)
					require.Equal(t, pyError{kind: "ValueError", msg: tt.wantErr}, *pe)

					return
				}

				require.NoError(t, r.err)
				require.Equal(t, tt.want, r.v)
			case <-time.After(spinGuard):
				t.Fatal("States.ArrayRange did not return")
			}
		})
	}
}
