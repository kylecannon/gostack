package stepfunctions_test

import (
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
	kPendingRedrive = "pendingRedrive"
	kNotRedrivable  = "failuresNotRedrivable"
	kExecCounts     = "executionCounts"
	kItemCounts     = "itemCounts"
	evMapRedriven   = "MapRunRedriven"
	nRunning        = "running"
	nSucceeded      = "succeeded"
	nAborted        = "aborted"
	nFailed         = "failed"
	nTotal          = "total"
)

// TestRedriveExecutionDistributedMap redrives an execution whose distributed Map
// failed. DescribeMapRun says nothing of redrives before one, and after it what
// waits to run again and what runs, under the ARN the map run had.
func TestRedriveExecutionDistributedMap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := startMapRun(t, `"MaxConcurrency":2,"ToleratedFailureCount":1,`, 5)
		r.end(1, opSendSuccess)
		r.end(2, opSendFailure)

		require.Equal(t, statusFailed, r.local.describe(r.exec)[kStatus])
		require.Equal(t, redrivable, r.local.describe(r.exec)[kRedriveStatus])
		require.Equal(t, map[string]int{nSucceeded: 1, nFailed: 2, nAborted: 1, nTotal: 4}, r.counts())

		before := r.describe()
		require.Contains(t, before, kStopDate)
		require.NotContains(t, before, kRedriveCount)
		require.NotContains(t, before, kRedriveDate)
		require.NotContains(t, before[kItemCounts], kPendingRedrive)
		require.NotContains(t, before[kExecCounts], kNotRedrivable)

		// The item that was aborted has a task that no worker took.
		r.tokens = nil

		time.Sleep(time.Minute)

		answer := r.ok(opRedrive, obj{kExecutionArn: r.exec})
		synctest.Wait()
		require.Equal(t, statusRunning, r.local.describe(r.exec)[kStatus])

		after := r.describe()
		require.Equal(t, statusRunning, after[kStatus])
		require.NotContains(t, after, kStopDate)
		require.Equal(t, before[kStartDate], after[kStartDate])
		require.InDelta(t, 1, after[kRedriveCount], 0)
		require.Equal(t, answer[kRedriveDate], after[kRedriveDate])
		require.Equal(t, map[string]int{nSucceeded: 1, nRunning: 2, kPendingRedrive: 1, nTotal: 4}, r.counts())
		require.Contains(t, after[kItemCounts], kNotRedrivable)

		runs := list(t, r.ok(opListMapRuns, obj{kExecutionArn: r.exec}), kMapRuns)
		require.Len(t, runs, 1)
		require.NotContains(t, runs[0], kStopDate)

		r.update(obj{kMaxConcurrency: 4})
		require.Equal(t, map[string]int{nSucceeded: 1, nRunning: 4, nTotal: 5}, r.counts())

		r.end(4, opSendSuccess)

		out := r.local.describe(r.exec)
		require.Equal(t, statusDone, out[kStatus])
		require.JSONEq(t, `[1,2,3,4,5]`, str(t, out[kOutput]))
		require.Equal(t, map[string]int{nSucceeded: 5, nTotal: 5}, r.counts())
		require.Contains(t, r.describe(), kStopDate)
		require.Equal(t, statusDone, r.describe()[kStatus])

		r.p.Close(t.Context())
	})
}

// TestRedriveExecutionDistributedMapEvents: MapRunRedriven is in the history and
// in the log with the ARN of the map run and how often it was redriven.
func TestRedriveExecutionDistributedMapEvents(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		machine := l.machine("m", `{"StartAt":"D","States":{"D":{"Type":"Map","ItemProcessor":{
			"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"F","States":{
			"F":{"Type":"Fail"}}},"End":true}}}`, l.logged(levelAll))
		exec := l.start(machine, `[1]`, nil)
		synctest.Wait()

		arn := list(t, l.ok(opListMapRuns, obj{kExecutionArn: exec}), kMapRuns)[0][kMapRunArn]

		for range 2 {
			l.ok(opRedrive, obj{kExecutionArn: exec})
			synctest.Wait()
		}

		events := list(t, l.ok(opHistory, obj{kExecutionArn: exec}), kEvents)
		records := l.records(machine)
		require.Len(t, records, len(events))

		count := 0

		for i, ev := range events {
			require.Equal(t, ev[kType], records[i].Type)

			if ev[kType] != evMapRedriven {
				continue
			}

			count++

			require.Equal(t, map[string]any{kMapRunArn: arn, kRedriveCount: float64(count)}, ev["mapRunRedrivenEventDetails"])
			require.Equal(t, arn, records[i].Details[kMapRunArn])
			require.InDelta(t, count, records[i].Details[kRedriveCount], 0)
		}

		require.Equal(t, 2, count)
	})
}

// TestDescribeMapRunNotRedrivable: a child whose history is full is one of the
// failures that cannot be redriven, before there was a redrive too.
func TestDescribeMapRunNotRedrivable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		exec := l.start(l.machine("m", `{"StartAt":"D","States":{"D":{"Type":"Map","ItemProcessor":{
			"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"P","States":{
			"P":{"Type":"Pass","Next":"P"}}},"End":true}}}`, nil), `[1]`, nil)
		synctest.Wait()

		arn := list(t, l.ok(opListMapRuns, obj{kExecutionArn: exec}), kMapRuns)[0][kMapRunArn]

		for range 2 {
			d := l.ok(opDescribeMapRun, obj{kMapRunArn: arn})
			require.Equal(t, statusFailed, d[kStatus])

			for _, counts := range []string{kItemCounts, kExecCounts} {
				c, ok := d[counts].(map[string]any)
				require.True(t, ok)
				require.InDelta(t, 1, c[nFailed], 0)
				require.InDelta(t, 1, c[kNotRedrivable], 0)
			}

			l.ok(opRedrive, obj{kExecutionArn: exec})
			synctest.Wait()
		}

		require.Equal(t, statusFailed, l.describe(exec)[kStatus])
	})
}

// TestRedriveExecutionReadsS3Once: the items an ItemReader read from S3 are
// those the redrive goes on with when the object is gone.
func TestRedriveExecutionReadsS3Once(t *testing.T) {
	l := withS3(t)
	l.ok("CreateActivity", obj{kName: activityWork})
	l.s3(http.MethodPut, "/data", "")
	l.s3(http.MethodPut, "/data/rows.csv", "Col1\nv1\nv2\nv3\n")

	exec := l.start(l.machine("csv", strings.Replace(csvReader, `"P":{"Type":"Pass","End":true}`,
		`"P":{"Type":"Task","Resource":"`+activityPrefix+activityWork+`","End":true}`, 1), nil),
		`{"Bucket":"data","Key":"rows.csv"}`, nil)

	answer := func(op string) {
		task := l.ok(opGetTask, obj{kActivityArn: activityPrefix + activityWork})
		body := obj{kTaskToken: task[kTaskToken]}

		if op == opSendSuccess {
			body[kOutput] = task[kInput]
		}

		l.ok(op, body)
	}

	answer(opSendSuccess)
	answer(opSendFailure)
	require.Equal(t, statusFailed, l.awaitEndReal(exec)[kStatus])

	l.s3(http.MethodPut, "/data/rows.csv", "Other\nx\n")
	l.ok(opRedrive, obj{kExecutionArn: exec})
	answer(opSendSuccess)
	answer(opSendSuccess)

	out := l.awaitEndReal(exec)
	require.Equal(t, statusDone, out[kStatus], "%v", out)
	require.JSONEq(t, `{"Bucket":"data","Key":"rows.csv","out":{"rows":[{"Col1":"v1"},{"Col1":"v2"},{"Col1":"v3"}]}}`,
		str(t, out[kOutput]))
}

// countsAddUp checks what DescribeMapRun answers at any time of a map run with
// items children: each that was ever opened is in one of the counts.
func countsAddUp(t *testing.T, d map[string]any, items float64) {
	t.Helper()

	for _, name := range []string{kItemCounts, kExecCounts} {
		c, ok := d[name].(map[string]any)
		if !ok {
			t.Errorf("no %s in %v", name, d)

			return
		}

		sum := 0.0

		for _, member := range []string{
			"pending", nRunning, nSucceeded, nFailed, nAborted, "timedOut", kPendingRedrive,
		} {
			n, _ := c[member].(float64)
			sum += n
		}

		if sum != c[nTotal] || sum > items {
			t.Errorf("the %s of %v do not add up", name, d)
		}
	}
}

// startUnfinished starts an execution whose distributed Map has items children,
// of which every other one fails each time it runs, two at a time.
func (l *local) startUnfinished(items int) (exec string, arn any) {
	l.t.Helper()

	// Each child assigns a variable, and holds a Parallel state of its own.
	exec = l.start(l.machine("m", `{"StartAt":"D","States":{"D":{"Type":"Map","MaxConcurrency":2,"ToleratedFailureCount":3,
		"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"A","States":{
		"A":{"Type":"Pass","Assign":{"v.$":"$"},"Next":"P"},
		"P":{"Type":"Parallel","End":true,"Branches":[
			{"StartAt":"S","States":{"S":{"Type":"Pass","Parameters":{"v.$":"$v"},"End":true}}},
			{"StartAt":"C","States":{"C":{"Type":"Choice","Default":"S2","Choices":[
				{"Variable":"$v.fails","BooleanEquals":true,"Next":"F"}]},"F":{"Type":"Fail"},
				"S2":{"Type":"Pass","End":true}}}]}}},"End":true}}}`, nil),
		`[`+strings.Repeat(`{"fails":false},{"fails":true},`, items/2-1)+`{"fails":false},{"fails":true}]`, nil)

	require.Equal(l.t, statusFailed, l.awaitEndReal(exec)[kStatus])

	return exec, list(l.t, l.ok(opListMapRuns, obj{kExecutionArn: exec}), kMapRuns)[0][kMapRunArn]
}

// TestConcurrentRedrivesOfAMapRun reads, updates and stops the map run of an
// execution while redrives go on with it: one map run at every time, with counts
// that add up, and a number of redrives that only grows.
func TestConcurrentRedrivesOfAMapRun(t *testing.T) {
	const items = 40

	goroutines := runtime.NumGoroutine()

	p := stepfunctions.New(nil)
	l := &local{t: t, h: handlerFor(t, p, nil)}
	exec, arn := l.startUnfinished(items)

	var wg sync.WaitGroup

	call := func(op string, body obj, answers ...int) map[string]any {
		status, out := l.call(targetSFN, op, body)

		if !slices.Contains(answers, status) {
			t.Errorf("%s answered %d: %v", op, status, out)
		}

		return out
	}

	for i := range 6 {
		wg.Go(func() {
			seen := 0.0

			for n := range 40 {
				call(opRedrive, obj{kExecutionArn: exec}, http.StatusOK, http.StatusBadRequest)

				if n%5 == i%5 {
					call(opStop, obj{kExecutionArn: exec}, http.StatusOK)
				}

				call(opUpdateMapRun, obj{kMapRunArn: arn, kMaxConcurrency: n%3 + 1}, http.StatusOK, http.StatusBadRequest)

				d := call(opDescribeMapRun, obj{kMapRunArn: arn}, http.StatusOK)
				countsAddUp(t, d, items)

				redrives, _ := d[kRedriveCount].(float64)
				if redrives < seen {
					t.Errorf("%v redrives after %v", redrives, seen)
				}

				seen = redrives

				if runs := list(t, call(opListMapRuns, obj{kExecutionArn: exec}, http.StatusOK), kMapRuns); len(runs) != 1 {
					t.Errorf("%d map runs", len(runs))
				}
			}
		})
	}

	wg.Wait()

	l.awaitEndReal(exec)

	d := l.ok(opDescribeMapRun, obj{kMapRunArn: arn})
	countsAddUp(t, d, items)
	require.Positive(t, d[kRedriveCount])

	p.Close(t.Context())
	requireGoroutines(t, goroutines)
}

// requireGoroutines waits until no more goroutines run than most.
func requireGoroutines(t *testing.T, most int) {
	t.Helper()

	require.Eventually(t, func() bool { return runtime.NumGoroutine() <= most+1 }, 10*time.Second, time.Millisecond,
		"goroutines are left")
}

// TestConcurrentEndsOfARedrivenMapRun stops, resets or closes while redrives go
// on with a map run: nothing runs once they are through.
func TestConcurrentEndsOfARedrivenMapRun(t *testing.T) {
	const items = 40

	for name, end := range map[string]func(p *stepfunctions.Provider, l *local, exec string){
		"stop":  func(_ *stepfunctions.Provider, l *local, exec string) { l.ok(opStop, obj{kExecutionArn: exec}) },
		"reset": func(p *stepfunctions.Provider, _ *local, _ string) { p.Reset("", "") },
		"close": func(p *stepfunctions.Provider, l *local, _ string) { p.Close(l.t.Context()) },
	} {
		t.Run(name, func(t *testing.T) {
			for round := range 10 {
				goroutines := runtime.NumGoroutine()

				p := stepfunctions.New(nil)
				l := &local{t: t, h: handlerFor(t, p, nil)}
				exec, arn := l.startUnfinished(items)

				var wg sync.WaitGroup

				for range 3 {
					wg.Go(func() {
						for range 5 {
							l.call(targetSFN, opRedrive, obj{kExecutionArn: exec})
							l.call(targetSFN, opUpdateMapRun, obj{kMapRunArn: arn, kMaxConcurrency: round + 1})
						}
					})
				}

				time.Sleep(time.Duration(round) * 200 * time.Microsecond)
				end(p, l, exec)
				wg.Wait()

				if name == "stop" {
					l.awaitEndReal(exec)
					countsAddUp(t, l.ok(opDescribeMapRun, obj{kMapRunArn: arn}), items)
				}

				p.Close(t.Context())
				requireGoroutines(t, goroutines)
			}
		})
	}
}

// TestUpdateARedrivenMapRun raises the concurrency of a redriven map run, which
// opens as many children as it leaves room for, and no more than are to run.
func TestUpdateARedrivenMapRun(t *testing.T) {
	for _, limit := range []int{2, 3, 9, 0} {
		t.Run(strconv.Itoa(limit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The items 1, 3 and 5 succeed, and 2, 4 and 6 run.
				r := startMapRun(t, `"MaxConcurrency":5,`, 6)
				r.take()

				for i, token := range r.tokens {
					if i%2 == 0 {
						r.ok(opSendSuccess, obj{kTaskToken: token, kOutput: r.inputs[token]})
						synctest.Wait()
					}
				}

				r.ok(opStop, obj{kExecutionArn: r.exec})
				synctest.Wait()

				r.tokens = nil
				r.ok(opRedrive, obj{kExecutionArn: r.exec})
				synctest.Wait()
				r.update(obj{kMaxConcurrency: 1})
				require.Equal(t, map[string]int{nSucceeded: 3, nRunning: 3, nTotal: 6}, r.counts())
				r.ok(opStop, obj{kExecutionArn: r.exec})
				r.ok(opRedrive, obj{kExecutionArn: r.exec})
				synctest.Wait()
				require.Equal(t, map[string]int{nSucceeded: 3, nRunning: 1, kPendingRedrive: 2, nTotal: 6}, r.counts())

				r.update(obj{kMaxConcurrency: limit})

				want := map[string]int{nSucceeded: 3, nRunning: 3, nTotal: 6}
				if limit == 2 {
					want[nRunning], want[kPendingRedrive] = 2, 1
				}

				require.Equal(t, want, r.counts())
				r.p.Close(t.Context())
			})
		})
	}
}
