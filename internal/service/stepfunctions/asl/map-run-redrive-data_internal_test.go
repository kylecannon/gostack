package asl

import (
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// readerFields are those of a distributed Map whose ItemReader reads the object
// f, one child at a time.
const readerFields = `"MaxConcurrency":1,"ItemReader":{"Resource":"arn:aws:states:::s3:getObject",
	"ReaderConfig":{"InputType":"JSON"},"Parameters":{"Bucket":"b","Key":"f"}},`

// The names of the cases of where the items are from, and the call of a reader.
const (
	fromInput  = "of the input"
	fromReader = "of an ItemReader"
	getObject  = "getObject"
	getF       = "getObject f"
	// clientError is the kind of the error of an S3 call that fails.
	clientError = "ClientError"
)

// bucket is an s3Files whose missing objects are errors.
func bucket(objects map[string]string) *s3Files { return &s3Files{bodies: objects} }

func (s *s3Files) strict(action string, parameters any) (any, error) {
	p, _ := parameters.(*Object)
	key, _ := p.Value("Key").(string)

	if _, ok := s.bodies[key]; !ok && action == getObject {
		s.calls = append(s.calls, action+" "+key)

		return nil, &pyError{kind: clientError, msg: "NoSuchKey"}
	}

	return s.call(action, parameters)
}

// countType is how many events of x are of type typ.
func countType(x *Execution, typ string) int {
	n := 0

	for _, ev := range x.History() {
		if *ev.Type == typ {
			n++
		}
	}

	return n
}

// The items an ItemReader read are kept, so an object that changed or went since
// changes nothing.
func Test_redriveItemReader(t *testing.T) {
	for name, change := range map[string]func(map[string]string){
		"changed": func(objects map[string]string) { objects["f"] = `[9]` },
		"gone":    func(objects map[string]string) { delete(objects, "f") },
	} {
		for _, typ := range []string{typStandard, typExpress} {
			t.Run(name+" "+typ, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					files := bucket(map[string]string{"f": fiveItems})
					h := newWorkHost()
					h.s3 = files.strict
					h.answer = (&answers{times: 2, id: "B", in: []string{`{"k":[2.0,null]}`}}).answer

					x := startRedrivable(t, distributedWork(typ, readerFields, twoTasks), `{}`, h)
					<-x.Done()

					for range 2 {
						change(files.bodies)
						require.Equal(t, MapRunCounts{Succeeded: 2, ResultsWritten: 2, Failed: 1, Total: 3}, onlyRun(t, x).Items)
						// Nothing is kept of the items that need no other run.
						require.Equal(t, `[null,null,{"k":[2.0,null]},3,4]`, x.redrive.left.progress.children.items.text)

						x = redrive(t, x)
						<-x.Done()
					}

					require.Equal(t, fiveItems, succeeded(t, x))
					require.Equal(t, []string{getF}, files.calls)
					require.Equal(t, MapRunCounts{Succeeded: 5, ResultsWritten: 5, Total: 5}, onlyRun(t, x).Items)
				})
			})
		}
	}
}

// A map run that ended before it had its items reads them after the redrive: the
// same one, but for a failure that is States.Runtime.
func Test_redriveItemReaderReadsAgain(t *testing.T) {
	for name, tt := range map[string]struct {
		objects map[string]string
		errName string
		runs    int
	}{
		"no list":   {map[string]string{"f": `{}`}, statesItemReaderFailed, 1},
		"no object": {map[string]string{}, statesRuntime, 2},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				files := bucket(tt.objects)
				h := newWorkHost()
				h.s3 = files.strict

				x := startRedrivable(t, distributedWork(typStandard, readerFields, twoTasks), `{}`, h)
				<-x.Done()
				require.Equal(t, tt.errName, *x.Result().Error)

				files.bodies["f"] = fiveItems

				x = redrive(t, x)
				require.Equal(t, fiveItems, succeeded(t, x))
				require.Equal(t, []string{getF, getF}, files.calls)

				runs := x.MapRuns()
				require.Len(t, runs, tt.runs)
				require.Equal(t, MapRunCounts{Succeeded: 5, ResultsWritten: 5, Total: 5}, runs[tt.runs-1].Items)
				require.Equal(t, 2-tt.runs, countType(x, "MapRunRedriven"))
				require.Equal(t, tt.runs, countType(x, "MapStateStarted"))
			})
		})
	}
}

// Batches are the children: a failed one runs again as it was, and the items it
// holds are what the item counts change by.
func Test_redriveItemBatcher(t *testing.T) {
	const batcher = `"ItemSelector":{"v.$":"$$.Map.Item.Value"},"ItemBatcher":{"MaxItemsPerBatch":2,
		"BatchInput":{"of.$":"$.of"}},`

	for name, fields := range map[string]string{
		fromInput:  `"MaxConcurrency":1,` + batcher,
		fromReader: readerFields + batcher,
	} {
		for _, typ := range []string{typStandard, typExpress} {
			t.Run(name+" "+typ, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					input := strings.TrimSuffix(fiveInput, "}") + `,"of":{"a":1.0}}`
					definition := distributedWork(typ, fields, twoTasks)
					files := bucket(map[string]string{"f": fiveItems})

					h := newWorkHost()
					h.s3 = files.strict

					want := succeeded(t, startRedrivable(t, definition, input, h))
					require.Contains(t, want, `{"BatchInput":{"of":{"a":1.0}},"Items":[{"v":4}]}`)

					h = newWorkHost()
					h.s3 = files.strict
					h.answer = (&answers{times: 2, id: "B", in: []string{
						`{"BatchInput":{"of":{"a":1.0}},"Items":[{"v":{"k":[2.0,null]}},{"v":3}]}`,
					}}).answer

					x := startRedrivable(t, definition, input, h)

					for range 2 {
						<-x.Done()

						r := onlyRun(t, x)
						require.Equal(t, MapRunCounts{Succeeded: 2, ResultsWritten: 2, Failed: 2, Total: 4}, r.Items)
						require.Equal(t, MapRunCounts{Succeeded: 1, ResultsWritten: 1, Failed: 1, Total: 2}, r.Executions)

						x = redrive(t, x)
						time.Sleep(time.Second / 2)
						synctest.Wait()

						r = onlyRun(t, x)
						require.Equal(t, MapRunCounts{Succeeded: 2, ResultsWritten: 2, Running: 2, Total: 4}, r.Items)
						require.Equal(t, MapRunCounts{Succeeded: 1, ResultsWritten: 1, Running: 1, Total: 2}, r.Executions)
					}

					require.Equal(t, want, succeeded(t, x))

					r := onlyRun(t, x)
					require.Equal(t, MapRunCounts{Succeeded: 5, ResultsWritten: 5, Total: 5}, r.Items)
					require.Equal(t, MapRunCounts{Succeeded: 3, ResultsWritten: 3, Total: 3}, r.Executions)
				})
			})
		}
	}
}

// A ResultWriter that failed writes again after the redrive, with no child run
// again, as often as it takes.
func Test_redriveResultWriter(t *testing.T) {
	const writer = `"ResultWriter":{"Resource":"arn:aws:states:::s3:putObject",
		"Parameters":{"Bucket":"out","Prefix":"p"}},`

	for name, tt := range map[string]struct {
		fields string
		// child is whether the run is stopped before that, in its children.
		child bool
	}{
		fromInput:                         {writer, false},
		fromReader:                        {readerFields + writer, false},
		"after a child that ran again":    {writer, true},
		"of batches":                      {`"ItemBatcher":{"MaxItemsPerBatch":2},` + writer, false},
		"of batches an ItemReader read":   {readerFields + `"ItemBatcher":{"MaxItemsPerBatch":2},` + writer, false},
		"of batches, after one ran again": {`"ItemBatcher":{"MaxItemsPerBatch":5},` + writer, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var puts []string

				fails := 2
				h := newWorkHost()
				h.s3 = func(action string, parameters any) (any, error) {
					if action == getObject {
						return fiveItems, nil
					}

					puts = append(puts, Compact(parameters))
					if len(puts) <= fails {
						return nil, &pyError{kind: clientError, msg: "no such bucket"}
					}

					return NewObject(), nil
				}

				x := startRedrivable(t, distributedWork(typStandard, tt.fields, twoTasks), fiveInput, h)

				if tt.child {
					time.Sleep(1500 * time.Millisecond)
					require.True(t, x.Stop(nil, nil, time.Now()))
					x = redrive(t, x)
				}

				<-x.Done()
				require.Equal(t, statesRuntime, *x.Result().Error)

				calls, redrives := h.called(), onlyRun(t, x).Redrives

				for range fails {
					r := onlyRun(t, x)
					require.Equal(t, MapRunSucceeded, r.Status)
					require.Equal(t, int64(5), r.Items.ResultsWritten)

					x = redrive(t, x)
					<-x.Done()
				}

				r := onlyRun(t, x)
				require.Equal(t, `{"MapRunArn":"`+r.ARN+`","ResultWriterDetails":{"Bucket":"out","Key":"p/`+
					r.ARN[strings.LastIndexByte(r.ARN, ':')+1:]+`/manifest.json"}}`, succeeded(t, x))
				require.Equal(t, calls, h.called(), "a child ran again")
				require.Equal(t, redrives+2, r.Redrives)
				require.Equal(t, int64(5), r.Items.ResultsWritten)
				require.Equal(t, []string{puts[0], puts[0], puts[0]}, puts)
			})
		})
	}
}

// A state that fails once its map run has succeeded has the results: the map run
// is redriven without a child.
func Test_redriveMapRunThatSucceeded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		h.answer = (&answers{times: 1, id: "A", in: []string{"2"}}).answer

		x := startRedrivable(t, `{"QueryLanguage":"JSONata","StartAt":"D","States":{"D":{"Type":"Map",
			"Items":[1,2,3],"ToleratedFailureCount":1,"End":true,
			"Output":"{% $exists($states.context.Execution.RedriveCount) ? $states.result : $none %}",
			"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"A","States":{
			"A":{"Type":"Task","Resource":"arn:aws:states:::test:call","Arguments":{"id":"A","in":"{% $states.input %}"},
				"Output":"{% $states.result.in %}","End":true}}}}}}`, `{}`, h)
		<-x.Done()
		require.Equal(t, statesQueryEvalError, *x.Result().Error)
		require.Equal(t, MapRunSucceeded, onlyRun(t, x).Status)
		require.Empty(t, x.redrive.left.progress.children.left, "a record is kept of a child that never runs again")

		n := redrive(t, x)
		require.Equal(t, `[1,null,3]`, succeeded(t, n))
		require.Equal(t, 3, h.called())
		require.Equal(t, 1, countType(n, "MapRunRedriven"))
		// The failure it tolerated stays one, as no child runs again.
		require.Equal(t, MapRunCounts{Succeeded: 2, ResultsWritten: 2, Failed: 1, Total: 3}, onlyRun(t, n).Items)
	})
}

// The map run is a new one, with every child, when what the state hands out is
// something else by now, and when the state failed with States.Runtime or
// States.DataLimitExceeded.
func Test_redriveStartsANewMapRun(t *testing.T) {
	const jsonata = `{"QueryLanguage":"JSONata","StartAt":"D","States":{"D":{"Type":"Map","MaxConcurrency":1,FIELDS
		"End":true,"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"A",
		"States":{"A":{"Type":"Task","Resource":"arn:aws:states:::test:call","Arguments":{"i":"{% $states.input %}"},
			"End":true}}}}}}`

	failOnce := failCall(2)
	large := func(n int, _ *Object) (any, *Failure) {
		if n > 3 {
			return nil, nil
		}

		return strings.Repeat("x", maxStateBytes/2), nil
	}

	for name, tt := range map[string]struct {
		definition string
		answer     func(int, *Object) (any, *Failure)
		errName    string
		// calls are those of both runs, and total the children of the new one.
		calls int
		total int64
	}{
		"other items": {
			strings.Replace(jsonata, "FIELDS",
				`"Items":"{% [1..($exists($states.context.Execution.RedriveCount) ? 4 : 3)] %}",`, 1),
			failOnce, statesExceedTolerance, 2 + 4, 4,
		},
		"other batches": {
			strings.Replace(jsonata, "FIELDS", `"Items":[1,2,3,4],"ItemBatcher":{
				"MaxItemsPerBatch":"{% $exists($states.context.Execution.RedriveCount) ? 1 : 2 %}"},`, 1),
			failOnce, statesExceedTolerance, 2 + 4, 4,
		},
		"States.DataLimitExceeded": {
			strings.Replace(jsonata, "FIELDS", `"Items":[1,2,3],`, 1), large, statesDataLimit, 3 + 3, 3,
		},
		"States.Runtime": {
			distributedWork(typStandard, `"ResultSelector":{"a.$":"$[0].out"},`,
				`"A":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"i.$":"$"},"End":true}`),
			func(n int, _ *Object) (any, *Failure) {
				if n > 3 {
					return obj("out", int64(1)), nil
				}

				return nil, nil
			},
			statesRuntime, 3 + 3, 3,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newWorkHost()
				h.answer = tt.answer

				x := startRedrivable(t, tt.definition, `{"items":[1,2,3]}`, h)
				<-x.Done()
				require.Equal(t, tt.errName, *x.Result().Error)

				before := onlyRun(t, x)

				x = redrive(t, x)
				succeeded(t, x)

				runs := x.MapRuns()
				require.Len(t, runs, 2)
				require.Equal(t, before, runs[0])
				require.NotEqual(t, before.ARN, runs[1].ARN)
				require.Zero(t, runs[1].Redrives)
				require.Equal(t, tt.total, runs[1].Executions.Total)
				require.Equal(t, tt.calls, h.called())
				require.Zero(t, countType(x, "MapRunRedriven"))
				require.Equal(t, 2, countType(x, "MapStateStarted"))
				require.Equal(t, 2, countType(x, "MapRunStarted"))
			})
		})
	}
}

// AWS redrives a map run 1,000 times. The next one fails the state with
// States.Runtime, after which the map run is a new one.
func Test_redriveMapRunLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		h.answer = (&answers{times: 2, id: "A", in: []string{"1"}}).answer

		x := startRedrivable(t, distributedWork(typStandard, ``, twoTasks), `{"items":[0,1]}`, h)
		<-x.Done()

		x.mapRuns[0].Redrives = maxMapRunRedrives - 1
		x = redrive(t, x)
		<-x.Done()
		require.Equal(t, statesExceedTolerance, *x.Result().Error)

		before := onlyRun(t, x)
		require.Equal(t, int32(maxMapRunRedrives), before.Redrives)

		x = redrive(t, x)
		<-x.Done()
		require.Equal(t, statesRuntime, *x.Result().Error)
		require.Equal(t, "An error occurred while executing the state 'D' (entered at the event id #2). The Map Run '"+
			before.ARN+"' has been redriven 1000 times, the most there can be.", *x.Result().Cause)
		require.Equal(t, before, onlyRun(t, x))

		x = redrive(t, x)
		require.Equal(t, `[0,1]`, succeeded(t, x))
		require.Len(t, x.MapRuns(), 2)
	})
}

// A Retry of the state after the redrive starts a new map run, which the next
// redrive goes on with.
func Test_redriveMapRunThenRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		h.answer = (&answers{times: 4, id: "B", in: []string{"1"}}).answer

		x := startRedrivable(t, distributedWork(typStandard, `"Retry":[{"ErrorEquals":["States.ALL"],
			"IntervalSeconds":5,"MaxAttempts":1}],`, twoTasks), `{"items":[0,1]}`, h)
		<-x.Done()
		require.Len(t, x.MapRuns(), 2)

		x = redrive(t, x)
		<-x.Done()

		runs := x.MapRuns()
		require.Len(t, runs, 3)
		require.Equal(t, []int32{0, 1, 0}, []int32{runs[0].Redrives, runs[1].Redrives, runs[2].Redrives})
		// Two attempts, B of item 1 alone, and one more attempt.
		require.Equal(t, 4+4+1+4, h.called())

		x = redrive(t, x)
		require.Equal(t, `[0,1]`, succeeded(t, x))
		require.Len(t, x.MapRuns(), 3)
		require.Equal(t, int32(1), x.MapRuns()[2].Redrives)
		require.Equal(t, 4+4+1+4+1, h.called())
	})
}

// The concurrency and the threshold that UpdateMapRun gave a map run outlive a
// redrive, also a threshold that the state names none of.
func Test_redriveMapRunKeepsUpdates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		h.answer = (&answers{times: 3, id: "B", in: []string{"0", "1"}}).answer

		x := startRedrivable(t, distributedWork(typStandard, `"MaxConcurrency":3,`, twoTasks), `{"items":[0,1,2]}`, h)
		synctest.Wait()
		require.True(t, x.UpdateMapRun(onlyRun(t, x).ARN, MapRunUpdate{
			MaxConcurrency: new(int64(2)), ToleratedFailureCount: new(int64(1)), ToleratedFailurePercentage: new(60.0),
		}))
		<-x.Done()
		require.Equal(t, MapRunCounts{Succeeded: 1, ResultsWritten: 1, Failed: 2, Total: 3}, onlyRun(t, x).Items)

		x = redrive(t, x)
		require.Contains(t, []string{`[null,1,2]`, `[0,null,2]`}, succeeded(t, x))

		r := onlyRun(t, x)
		require.Equal(t, int64(2), r.MaxConcurrency)
		require.Equal(t, int64(1), r.ToleratedFailureCount)
		require.InDelta(t, 60.0, r.ToleratedFailurePercentage, 0)
	})
}

// countAborted adds one to aborted for each map run of x that did not succeed,
// by its ARN, and requires that it was aborted.
func countAborted(t *testing.T, x *Execution, aborted map[string]int32) {
	t.Helper()

	for _, r := range x.MapRuns() {
		sums(t, r)

		if r.Status != MapRunSucceeded {
			require.Equal(t, MapRunAborted, r.Status)

			aborted[r.ARN]++
		}
	}
}

// A distributed Map goes on inside a Parallel branch, an inline Map and the
// child of another one, also when a branch beside it was what failed.
func Test_redriveDistributedMapInside(t *testing.T) {
	inner := distributedWork(typStandard, `"MaxConcurrency":1,`, twoTasks)
	beside := `{"StartAt":"F","States":{"F":{"Type":"Task","Resource":"arn:aws:states:::test:call",
		"Parameters":{"id":"F","in":0,"s":2.5},"OutputPath":"$.id","End":true}}}`

	for name, tt := range map[string]struct {
		definition string
		input      string
		// stop is when the run is stopped, 0 when the task F fails.
		stop   time.Duration
		output string
		runs   int
	}{
		"in a branch, stopped": {
			`{"StartAt":"P","States":{"P":{"Type":"Parallel","Branches":[` + inner + `,` + beside + `],"End":true}}}`,
			`{"items":[0,1,2]}`, 3500 * time.Millisecond, `[[0,1,2],"F"]`, 1,
		},
		"in a branch beside one that fails": {
			`{"StartAt":"P","States":{"P":{"Type":"Parallel","Branches":[` + inner + `,` + beside + `],"End":true}}}`,
			`{"items":[0,1,2]}`, 0, `[[0,1,2],"F"]`, 1,
		},
		"in an inline Map": {
			`{"StartAt":"I","States":{"I":{"Type":"Map","ItemProcessor":` + inner + `,"End":true}}}`,
			`[{"items":[0]},{"items":[1,2,3]},{"items":[]}]`, 2500 * time.Millisecond, `[[0],[1,2,3],[]]`, 3,
		},
		"in the child of another": {
			strings.Replace(distributedWork(typStandard, ``, distributedState(typStandard, `"MaxConcurrency":1,`, twoTasks)),
				`"StartAt":"A","States":{"D"`, `"StartAt":"D","States":{"D"`, 1),
			`{"items":[{"items":[0]},{"items":[1,2,3]},{"items":[]}]}`, 2500 * time.Millisecond, `[[0],[1,2,3],[]]`, 4,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newWorkHost()
				h.answer = (&answers{times: 2, id: "F", in: []string{"0"}}).answer

				if tt.stop > 0 {
					h.answer = nil
				}

				x := startRedrivable(t, tt.definition, tt.input, h)
				want := map[string]int32{}

				for cut := 0; cut == 0 || cut == 1 && tt.stop == 0; cut++ {
					if tt.stop > 0 {
						time.Sleep(tt.stop)
						require.True(t, x.Stop(nil, nil, time.Now()))
					}

					<-x.Done()
					countAborted(t, x, want)
					x = redrive(t, x)
				}

				require.Equal(t, tt.output, succeeded(t, x))

				for params, n := range h.finished() {
					require.Equal(t, 1, n, params)
				}

				require.Len(t, x.MapRuns(), tt.runs)

				for _, r := range x.MapRuns() {
					sums(t, r)
					require.Equal(t, MapRunSucceeded, r.Status)
					require.Equal(t, want[r.ARN], r.Redrives)
				}
			})
		})
	}
}

// A child whose own history is full failed for good: it does not run again, and
// counts towards the threshold. One of type EXPRESS starts again like any other.
func Test_redriveLostChildren(t *testing.T) {
	const loops = `"A":{"Type":"Choice","Choices":[{"Variable":"$","NumericEquals":0,"Next":"L"}],"Default":"B"},
		"L":{"Type":"Pass","Next":"L"},
		"B":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"id":"B","in.$":"$"},"OutputPath":"$.in",
			"End":true}`

	fails := func() *workHost {
		h := newWorkHost()
		h.answer = (&answers{times: 1, id: "B", in: []string{"1"}}).answer

		return h
	}

	t.Run("tolerated", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := fails()
			x := startRedrivable(t, distributedWork(typStandard, `"MaxConcurrency":1,"ToleratedFailureCount":1,`, loops),
				`{"items":[0,1,2]}`, h)
			<-x.Done()
			require.Equal(t, MapRunCounts{Failed: 2, FailuresNotRedrivable: 1, Total: 2}, onlyRun(t, x).Items)

			x = redrive(t, x)
			require.Equal(t, `[null,1,2]`, succeeded(t, x))
			require.Equal(t, 3, h.called())

			want := MapRunCounts{Succeeded: 2, ResultsWritten: 2, Failed: 1, FailuresNotRedrivable: 1, Total: 3}
			require.Equal(t, want, onlyRun(t, x).Items)
			require.Equal(t, want, onlyRun(t, x).Executions)
		})
	})

	t.Run("not tolerated", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := fails()
			x := startRedrivable(t, distributedWork(typStandard, `"MaxConcurrency":1,`, loops), `{"items":[0,1,2]}`, h)
			<-x.Done()

			last := x.Result().Events
			x = redrive(t, x)
			<-x.Done()

			require.Equal(t, statesExceedTolerance, *x.Result().Error)
			require.Zero(t, h.called())
			require.Equal(t, MapRunCounts{Failed: 1, FailuresNotRedrivable: 1, Total: 1}, onlyRun(t, x).Items)
			require.Equal(t, "MapRunRedriven", *x.History()[last+1].Type)
			require.Equal(t, "MapRunFailed", *x.History()[last+2].Type)
		})
	})

	t.Run(typExpress, func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := fails()
			x := startRedrivable(t, distributedWork(typExpress, `"MaxConcurrency":1,"ToleratedFailureCount":1,`, loops),
				`{"items":[0,1,2]}`, h)
			<-x.Done()
			require.Equal(t, MapRunCounts{Failed: 2, Total: 2}, onlyRun(t, x).Items)

			opened := x.opened
			x = redrive(t, x)
			require.Equal(t, `[null,1,2]`, succeeded(t, x))
			require.Equal(t, opened+3, x.opened, "the first child runs again too")
			require.Equal(t, MapRunCounts{Succeeded: 2, ResultsWritten: 2, Failed: 1, Total: 3}, onlyRun(t, x).Items)
		})
	})
}

// What has no text that reads back is kept as it is: a result, an item that was
// read, and the input and a variable of a child.
func Test_redriveKeepsValuesOfChildren(t *testing.T) {
	for name, fields := range map[string]string{fromInput: `"MaxConcurrency":1,`, fromReader: readerFields} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newWorkHost()
				h.s3 = bucket(map[string]string{"f": `[1e999,[-1e999],3,{"a":1e999}]`}).strict
				h.answer = (&answers{times: 1, id: "B", in: []string{`[-Infinity]`}}).answer

				x := startRedrivable(t, distributedWork(typStandard, fields, twoTasks),
					`{"items":[1e999,[-1e999],3,{"a":1e999}]}`, h)
				<-x.Done()
				require.Equal(t, map[int]any{0: math.Inf(1)}, x.redrive.left.progress.children.results.values)

				x = redrive(t, x)
				<-x.Done()
				require.Equal(t, []any{math.Inf(1), []any{math.Inf(-1)}, int64(3), obj("a", math.Inf(1))}, x.Result().Output)
			})
		})
	}
}

// An execution that ended holds no frame of a child, nor a value where the text
// of it does, and nothing of a child of type EXPRESS.
func Test_redriveKeepsChildrenAsText(t *testing.T) {
	for _, typ := range []string{typStandard, typExpress} {
		t.Run(typ, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				x := startRedrivable(t, distributedWork(typ, `"MaxConcurrency":2,`, twoTasks), `{"items":[[0],[1],[2],[3]]}`,
					newWorkHost())
				time.Sleep(3500 * time.Millisecond)
				require.True(t, x.Stop(nil, nil, time.Now()))

				c := x.redrive.left.progress.children
				require.Nil(t, c.run)
				require.Equal(t, []partState{partSucceeded, partSucceeded, partAborted, partAborted}, c.states)
				require.Equal(t, savedList{text: `[[0],[1],null,null]`}, c.results)
				require.Equal(t, savedList{}, c.items)

				if typ == typExpress {
					require.Empty(t, c.left)

					return
				}

				require.Len(t, c.left, 2)
				require.Equal(t, savedText(`"A"`), c.left[2].input)
				require.Equal(t, map[string]string{"seen": `[2]`}, c.left[2].vars.texts)
			})
		})
	}
}

// A stop while a redrive puts the items into batches again finds the map run as
// it was, and the next redrive goes on with it.
func Test_redriveStoppedWhileBatching(t *testing.T) {
	items := "[0" + strings.Repeat(",0", 20*stepBudget) + "]"

	synctest.Test(t, func(t *testing.T) {
		h := newWorkHost()
		h.answer = failCall(3)

		x := startRedrivable(t, distributedWork(typStandard, `"MaxConcurrency":1,"ItemBatcher":{"MaxItemsPerBatch":500},`,
			`"A":{"Type":"Task","Resource":"arn:aws:states:::test:call","Parameters":{"in.$":"$"},"OutputPath":"$.none",
				"ResultSelector":{"none":1},"End":true}`), `{"items":`+items+`}`, h)

		early := 0

		for range 40 {
			<-x.Done()

			before := onlyRun(t, x)
			n := redrive(t, x)
			n.Stop(nil, nil, time.Now())
			<-n.Done()

			// Stopped before its first turn, between two of them or at the last child.
			if onlyRun(t, n) == before {
				early++
			}

			x = n
		}

		t.Logf("%d of 40 stops found the map run as it was", early)

		x = redrive(t, x)
		require.Equal(t, `[1,1,1]`, succeeded(t, x))
		require.Equal(t, MapRunCounts{Succeeded: 3, ResultsWritten: 3, Total: 3}, onlyRun(t, x).Executions)
	})
}
