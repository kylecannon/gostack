package stepfunctions_test

import (
	"maps"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	opListMapRuns    = "ListMapRuns"
	opDescribeMapRun = "DescribeMapRun"
	opUpdateMapRun   = "UpdateMapRun"
	kMapRunArn       = "mapRunArn"
	kMapRuns         = "mapRuns"
	kMaxConcurrency  = "maxConcurrency"
	kToleratedCount  = "toleratedFailureCount"
	kToleratedShare  = "toleratedFailurePercentage"
	kReason          = "reason"
	codeValidation   = "ValidationException"
	codeInvalidARN   = "InvalidArn"
	statusAborted    = "ABORTED"
	reasonCompleted  = "CANNOT_UPDATE_COMPLETED_MAP_RUN"
	mapRunPrefix     = "arn:aws:states:us-east-1:000000000000:mapRun:"
)

// activityMap is a distributed Map state with the given fields whose items are
// tasks of the activity work, so that an item runs until the test ends it.
func activityMap(fields string) string {
	return `{"StartAt":"M","States":{"M":{"Type":"Map",` + fields + `
		"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"T",
		"States":{"T":{"Type":"Task","Resource":"` + activityPrefix + activityWork + `","End":true}}},"End":true}}}`
}

// mapRun is one map run of an execution whose items are tasks of an activity.
type mapRun struct {
	*local

	p         *stepfunctions.Provider
	exec, arn string
	// tokens are the task tokens of the items a worker took and has not ended,
	// and inputs what each of them got.
	tokens []string
	inputs map[string]string
}

// startMapRun starts an execution of activityMap(fields) over items numbers and
// waits until its first items run.
func startMapRun(t *testing.T, fields string, items int) *mapRun {
	t.Helper()

	p := stepfunctions.New(nil)
	r := &mapRun{local: &local{t: t, h: handlerFor(t, p, nil)}, p: p, inputs: map[string]string{}}
	r.ok("CreateActivity", obj{kName: activityWork})

	r.exec = r.start(r.machine("m", activityMap(fields), nil), numbers(items), nil)
	synctest.Wait()

	runs := list(t, r.ok(opListMapRuns, obj{kExecutionArn: r.exec}), kMapRuns)
	require.Len(t, runs, 1)
	r.arn = str(t, runs[0][kMapRunArn])

	return r
}

// numbers is the array of the numbers from 1 to n.
func numbers(n int) string {
	items := make([]string, n)
	for i := range items {
		items[i] = jsonNumber(i + 1)
	}

	return "[" + strings.Join(items, ",") + "]"
}

// update sends UpdateMapRun with the settings and waits until the execution has
// taken it in.
func (r *mapRun) update(settings obj) {
	r.t.Helper()

	body := maps.Clone(settings)
	body[kMapRunArn] = r.arn

	require.Empty(r.t, r.ok(opUpdateMapRun, body))
	synctest.Wait()
}

// take polls the tasks of every item that runs and that no worker has.
func (r *mapRun) take() {
	r.t.Helper()

	arn := activityPrefix + activityWork
	for range stepfunctions.QueuedActivityTasks(r.p, benchAccount, benchRegion, arn) {
		task := r.ok(opGetTask, obj{kActivityArn: arn})
		token := str(r.t, task[kTaskToken])
		r.tokens = append(r.tokens, token)
		r.inputs[token] = str(r.t, task[kInput])
	}
}

// end ends the n items that have run the longest with op: SendTaskSuccess, with
// their input as the result, or SendTaskFailure.
func (r *mapRun) end(n int, op string) {
	r.t.Helper()
	r.take()
	require.GreaterOrEqual(r.t, len(r.tokens), n, "items running")

	for _, token := range r.tokens[:n] {
		body := obj{kTaskToken: token}
		if op == opSendSuccess {
			body[kOutput] = r.inputs[token]
		}

		r.ok(op, body)
	}

	r.tokens = r.tokens[n:]

	synctest.Wait()
}

// describe is the map run as DescribeMapRun answers it.
func (r *mapRun) describe() map[string]any {
	r.t.Helper()

	return r.ok(opDescribeMapRun, obj{kMapRunArn: r.arn})
}

// counts are the item counts of the map run that are not 0, which must be its
// execution counts too.
func (r *mapRun) counts() map[string]int {
	r.t.Helper()

	d := r.describe()
	require.Equal(r.t, d["itemCounts"], d["executionCounts"])

	items, ok := d["itemCounts"].(map[string]any)
	require.True(r.t, ok)

	counts := map[string]int{}

	for name, v := range items {
		if n, isNumber := v.(float64); isNumber && n != 0 && name != "resultsWritten" {
			counts[name] = int(n)
		}
	}

	return counts
}

// TestUpdateMapRun changes the concurrency and the tolerated failures of a
// running map run and reads what the run does.
func TestUpdateMapRun(t *testing.T) {
	const (
		running, succeeded, failed, aborted, total = "running", "succeeded", "failed", "aborted", "total"

		none = ``
		one  = `"MaxConcurrency":1,`
		four = `"MaxConcurrency":4,`
	)

	// step is an update, items that end after it, or both, and what the run
	// counts then.
	type step struct {
		update  obj
		end     int
		op      string
		want    map[string]int
		wantEnd string
	}

	tests := []struct {
		name  string
		give  string
		items int
		steps []step
	}{
		{
			"a higher concurrency opens waiting items at once", one, 5,
			[]step{
				{want: map[string]int{running: 1, total: 1}},
				{update: obj{kMaxConcurrency: 3}, want: map[string]int{running: 3, total: 3}},
				{end: 1, op: opSendSuccess, want: map[string]int{running: 3, succeeded: 1, total: 4}},
			},
		},
		{
			"0 is no limit", one, 5,
			[]step{{update: obj{kMaxConcurrency: 0}, want: map[string]int{running: 5, total: 5}}},
		},
		{
			"a concurrency past the items opens them all", one, 5,
			[]step{{update: obj{kMaxConcurrency: 2147483647}, want: map[string]int{running: 5, total: 5}}},
		},
		{
			"a limit on a run without one opens nothing until under it", none, 5,
			[]step{
				{update: obj{kMaxConcurrency: 1}, want: map[string]int{running: 5, total: 5}},
				{end: 5, op: opSendSuccess, want: map[string]int{succeeded: 5, total: 5}, wantEnd: statusDone},
			},
		},
		{
			"a lower concurrency lets running items finish", four, 8,
			[]step{
				{update: obj{kMaxConcurrency: 2}, want: map[string]int{running: 4, total: 4}},
				{end: 1, op: opSendSuccess, want: map[string]int{running: 3, succeeded: 1, total: 4}},
				{end: 1, op: opSendSuccess, want: map[string]int{running: 2, succeeded: 2, total: 4}},
				{end: 1, op: opSendSuccess, want: map[string]int{running: 2, succeeded: 3, total: 5}},
				{end: 2, op: opSendSuccess, want: map[string]int{running: 2, succeeded: 5, total: 7}},
			},
		},
		{
			"a concurrency lowered and raised again opens only what is missing", four, 8,
			[]step{
				{update: obj{kMaxConcurrency: 1}, want: map[string]int{running: 4, total: 4}},
				{update: obj{kMaxConcurrency: 4}, want: map[string]int{running: 4, total: 4}},
				{
					update: obj{kMaxConcurrency: 1}, end: 2, op: opSendSuccess,
					want: map[string]int{running: 2, succeeded: 2, total: 4},
				},
				{update: obj{kMaxConcurrency: 4}, want: map[string]int{running: 4, succeeded: 2, total: 6}},
				{end: 1, op: opSendSuccess, want: map[string]int{running: 4, succeeded: 3, total: 7}},
			},
		},
		{
			"a count the failures pass fails the run", four + `"ToleratedFailureCount":5,`, 8,
			[]step{
				{end: 2, op: opSendFailure, want: map[string]int{running: 4, failed: 2, total: 6}},
				{update: obj{kToleratedCount: 2}, want: map[string]int{running: 4, failed: 2, total: 6}},
				{update: obj{kToleratedCount: 1}, want: map[string]int{aborted: 4, failed: 2, total: 6}, wantEnd: statusFailed},
			},
		},
		{
			"a percentage the failures pass fails the run", four + `"ToleratedFailurePercentage":50,`, 8,
			[]step{
				{end: 2, op: opSendFailure, want: map[string]int{running: 4, failed: 2, total: 6}},
				{update: obj{kToleratedShare: 25}, want: map[string]int{running: 4, failed: 2, total: 6}},
				{update: obj{kToleratedShare: 24.5}, want: map[string]int{aborted: 4, failed: 2, total: 6}, wantEnd: statusFailed},
			},
		},
		{
			"a count where the state tolerates no failure", four, 8,
			[]step{
				{
					update: obj{kToleratedCount: 1}, end: 1, op: opSendFailure,
					want: map[string]int{running: 4, failed: 1, total: 5},
				},
				{end: 1, op: opSendFailure, want: map[string]int{aborted: 3, failed: 2, total: 5}, wantEnd: statusFailed},
			},
		},
		{
			"a percentage where the state tolerates no failure", four, 8,
			[]step{{
				update: obj{kToleratedShare: 12.5}, end: 1, op: opSendFailure,
				want: map[string]int{running: 4, failed: 1, total: 5},
			}},
		},
		{
			"a tolerance the failures pass wins over a higher concurrency", four + `"ToleratedFailureCount":5,`, 8,
			[]step{
				{end: 1, op: opSendFailure, want: map[string]int{running: 4, failed: 1, total: 5}},
				{
					update: obj{kMaxConcurrency: 8, kToleratedCount: 0}, want: map[string]int{aborted: 4, failed: 1, total: 5},
					wantEnd: statusFailed,
				},
			},
		},
		{
			"an empty request changes nothing", one, 5,
			[]step{
				{update: obj{}, want: map[string]int{running: 1, total: 1}},
				{end: 1, op: opSendSuccess, want: map[string]int{running: 1, succeeded: 1, total: 2}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := startMapRun(t, tt.give, tt.items)

				for i, s := range tt.steps {
					if s.update != nil {
						r.update(s.update)
					}

					if s.end > 0 {
						r.end(s.end, s.op)
					}

					require.Equal(t, s.want, r.counts(), "step %d", i)

					out := r.ok(opDescribeExec, obj{kExecutionArn: r.exec})

					switch s.wantEnd {
					case "":
						require.Equal(t, statusRunning, out[kStatus])
						require.Equal(t, statusRunning, r.describe()[kStatus])
					case statusFailed:
						require.Equal(t, statusFailed, out[kStatus])
						require.Equal(t, "States.ExceedToleratedFailureThreshold", out[kError])
						require.Equal(t, statusFailed, r.describe()[kStatus])
						require.Equal(t, evMapRunFailed, r.lastEvents(3)[0])
					default:
						require.Equal(t, s.wantEnd, out[kStatus])
						require.JSONEq(t, numbers(tt.items), str(t, out[kOutput]), "each item ran once")
					}
				}

				r.ok(opStop, obj{kExecutionArn: r.exec})
				synctest.Wait()
			})
		})
	}
}

const evMapRunFailed = "MapRunFailed"

// lastEvents are the types of the last n events of the execution.
func (r *mapRun) lastEvents(n int) []string {
	types := r.eventTypes(r.exec)

	return types[len(types)-n:]
}

// TestUpdateMapRunDescribed reads back the values an update set, and those it
// left out as they were.
func TestUpdateMapRunDescribed(t *testing.T) {
	const fields = `"MaxConcurrency":2,"ToleratedFailureCount":3,"ToleratedFailurePercentage":40,`

	tests := []struct {
		name string
		give obj
		want [3]float64
	}{
		{"nothing", obj{}, [3]float64{2, 3, 40}},
		{"the concurrency", obj{kMaxConcurrency: 7}, [3]float64{7, 3, 40}},
		{"the count", obj{kToleratedCount: 5000000000}, [3]float64{2, 5000000000, 40}},
		{"the percentage", obj{kToleratedShare: 12.5}, [3]float64{2, 3, 12.5}},
		{"all three to 0", obj{kMaxConcurrency: 0, kToleratedCount: 0, kToleratedShare: 0}, [3]float64{}},
		{"the largest percentage", obj{kToleratedShare: 100}, [3]float64{2, 3, 100}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := startMapRun(t, fields, 3)
				r.update(tt.give)

				d := r.describe()
				require.Equal(t, []any{tt.want[0], tt.want[1], tt.want[2]},
					[]any{d[kMaxConcurrency], d[kToleratedCount], d[kToleratedShare]})

				r.ok(opStop, obj{kExecutionArn: r.exec})
				synctest.Wait()
			})
		})
	}
}

// TestUpdateMapRunEnded refuses an update of a map run that has ended, however
// it did, an empty one too, and leaves the run as it was.
func TestUpdateMapRunEnded(t *testing.T) {
	tests := []struct {
		name string
		end  func(r *mapRun)
		want string
	}{
		{"every item succeeded", func(r *mapRun) { r.end(2, opSendSuccess) }, statusDone},
		{"an item failed", func(r *mapRun) { r.end(1, opSendFailure) }, statusFailed},
		{"stopped", func(r *mapRun) { r.ok(opStop, obj{kExecutionArn: r.exec}) }, statusAborted},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := startMapRun(t, ``, 2)
				tt.end(r)
				synctest.Wait()

				before := r.describe()
				require.Equal(t, tt.want, before[kStatus])

				for _, settings := range []obj{{}, {kMaxConcurrency: 9}, {kToleratedCount: 9}, {kToleratedShare: 9}} {
					settings[kMapRunArn] = r.arn

					status, out := r.call(targetSFN, opUpdateMapRun, settings)
					require.Equal(t, http.StatusBadRequest, status, "%v", out)
					require.Equal(t, map[string]any{
						"__type": codeValidation, kReason: reasonCompleted,
						kMessage: "The Map Run has completed and cannot be updated: '" + r.arn + "'",
					}, out)
				}

				require.Equal(t, before, r.describe())
			})
		})
	}
}

// TestUpdateMapRunErrors refuses a request that names no map run or sets a
// value out of its range.
func TestUpdateMapRunErrors(t *testing.T) {
	const (
		unknown = mapRunPrefix + "m/label:0f8fad5b-d9cb-469f-a165-70867728950e"
		missing = "Request references a resource that does not exist."
		problem = " validation error detected: "
		low     = "failed to satisfy constraint: Member must have value greater than or equal to 0"
	)

	tests := []struct {
		name        string
		give        obj
		wantCode    string
		wantMessage string
	}{
		{"no ARN", obj{}, codeInvalidARN, "Invalid Arn: 'Invalid ARN prefix: '"},
		{"no ARN prefix", obj{kMapRunArn: "nope"}, codeInvalidARN, "Invalid Arn: 'Invalid ARN prefix: nope'"},
		{
			"the ARN of an execution",
			obj{kMapRunArn: execPrefix + "m:e"},
			codeInvalidARN,
			"Invalid arn: '" + execPrefix + "m:e'",
		},
		{
			"a map run ARN without its label",
			obj{kMapRunArn: mapRunPrefix + "m:id"},
			codeInvalidARN,
			"Invalid arn: '" + mapRunPrefix + "m:id'",
		},
		{"an unknown run", obj{kMapRunArn: unknown}, "ResourceNotFound", missing},
		{
			"a negative concurrency",
			obj{kMapRunArn: unknown, kMaxConcurrency: -1},
			codeValidation,
			"1" + problem + "Value '-1' at 'maxConcurrency' " + low,
		},
		{
			"a negative count",
			obj{kMapRunArn: unknown, kToleratedCount: -2},
			codeValidation,
			"1" + problem + "Value '-2' at 'toleratedFailureCount' " + low,
		},
		{
			"a percentage over 100",
			obj{kMapRunArn: unknown, kToleratedShare: 100.5},
			codeValidation,
			"1" + problem + "Value '100.5' at 'toleratedFailurePercentage' failed to satisfy constraint: " +
				"Member must have value less than or equal to 100",
		},
		{
			"two values out of range",
			obj{kMapRunArn: unknown, kMaxConcurrency: -1, kToleratedShare: -0.5},
			codeValidation,
			"2 validation errors detected: Value '-1' at 'maxConcurrency' " + low +
				"; Value '-0.5' at 'toleratedFailurePercentage' " + low,
		},
		{
			"an ARN over 2000 characters",
			obj{kMapRunArn: unknown + strings.Repeat("0", 2000)},
			codeValidation,
			"1" + problem + "Value '" + unknown + strings.Repeat("0", 2000) + "' at 'mapRunArn' failed to satisfy " +
				"constraint: Member must have length less than or equal to 2000",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { newLocal(t).fail(opUpdateMapRun, tt.give, tt.wantCode, tt.wantMessage) })
	}
}

// TestUpdateMapRunTakesEveryARN takes the ARN of every map run ListMapRuns
// answers: of a machine, of a version, and with any label a Map state may have.
func TestUpdateMapRunTakesEveryARN(t *testing.T) {
	for _, label := range []string{``, `"Label":"Rows",`, `"Label":"a/b(1)+é='@!.-_",`} {
		t.Run(label, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l := newLocal(t)
				l.ok("CreateActivity", obj{kName: activityWork})

				machine := l.machine("m.a-b_c", activityMap(label), nil)
				version := str(t, l.ok(opPublish, obj{kStateMachineArn: machine})[kStateMachineVersionArn])

				for _, arn := range []string{machine, version} {
					exec := l.start(arn, `[1]`, nil)
					synctest.Wait()

					for _, run := range list(t, l.ok(opListMapRuns, obj{kExecutionArn: exec}), kMapRuns) {
						l.ok(opUpdateMapRun, obj{kMapRunArn: run[kMapRunArn], kMaxConcurrency: 5})
						assert.InDelta(t, 5,
							l.ok(opDescribeMapRun, obj{kMapRunArn: run[kMapRunArn]})[kMaxConcurrency], 0)
					}

					l.ok(opStop, obj{kExecutionArn: exec})
				}

				synctest.Wait()
			})
		})
	}
}

// TestUpdateMapRunEndsAnExpressExecution fails the map run of an EXPRESS
// machine by an update, whose turn then ends the execution and drops it under
// the State's lock. An update that held that lock and ran the turn on its own
// goroutine would wait for itself.
func TestUpdateMapRunEndsAnExpressExecution(t *testing.T) {
	const definition = `{"StartAt":"M","States":{"M":{"Type":"Map","ToleratedFailureCount":1,
		"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"EXPRESS"},"StartAt":"C","States":{
			"C":{"Type":"Choice","Choices":[{"Variable":"$","NumericEquals":2,"Next":"F"}],"Default":"W"},
			"F":{"Type":"Fail"},"W":{"Type":"Wait","Seconds":3600,"End":true}}},"End":true}}}`

	synctest.Test(t, func(t *testing.T) {
		l := newLocal(t)
		exec := l.start(l.machine("fast", definition, obj{kType: express}), numbers(3), nil)
		synctest.Wait()

		arn := list(t, l.ok(opListMapRuns, obj{kExecutionArn: exec}), kMapRuns)[0][kMapRunArn]
		l.ok(opUpdateMapRun, obj{kMapRunArn: arn, kToleratedCount: 0})
		synctest.Wait()

		l.fail(opListMapRuns, obj{kExecutionArn: exec}, "ExecutionDoesNotExist", "")
		l.fail(opUpdateMapRun, obj{kMapRunArn: arn}, "ResourceNotFound", "")
	})
}
