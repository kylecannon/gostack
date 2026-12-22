package stepfunctions_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// The activity and task token matrix (docs/standards.md, "Benchmarks"): the
// activity API, GetActivityTask, the SendTask calls, and a standard machine
// whose one Task state waits for a task token or an activity, run end to end,
// all through the real gateway handler. Sub-benchmark names carry the axes,
// for example
//
//	BenchmarkCallbackTask/task=activity/input=16KiB/concurrency=16
//
// Every one of these calls takes the State's task lock, so each runs at
// concurrency 1 and 16; at 16 one iteration is 16 simultaneous calls, so ns/op
// is per sixteen. CreateActivity and DeleteActivity mark the state dirty, so
// they carry the persistence axis. A call that uses up what it acts on (an
// activity, a queued task, a task token) is made callbackRounds times by each
// caller, and then the state is emptied and filled again, untimed.

const (
	benchAccount, benchRegion = "000000000000", "us-east-1"
	execPrefix                = "arn:aws:states:us-east-1:000000000000:execution:"
	opCreateActivity          = "CreateActivity"
	// taskAnswer is the output a SendTaskSuccess gives its task.
	taskAnswer = `{"r":1}`
	// callbackRounds is how many calls each caller makes before the state is
	// emptied and filled again.
	callbackRounds = 64
	// heartbeatTask waits for a task token from a function it invokes, beating
	// at most an hour apart, so a cell never sees it time out.
	heartbeatTask = `{"StartAt":"T","States":{"T":{"Type":"Task",
		"Resource":"arn:aws:states:::lambda:invoke.waitForTaskToken","HeartbeatSeconds":3600,
		"Parameters":{"FunctionName":"` + fnARN + `","Payload":{"token.$":"$$.Task.Token"}},"End":true}}}`
)

var callbackConcurrency = []int{1, 16}

// sinksFor is one sink each for callers.
func sinksFor(callers int) []*sink {
	sinks := make([]*sink, callers)
	for caller := range callers {
		sinks[caller] = newSink()
	}

	return sinks
}

// roundBodies is the body of each caller's call in each round, built before
// timing.
func roundBodies(b *testing.B, callers int, body func(caller, round int) obj) [][][]byte {
	b.Helper()

	bodies := make([][][]byte, callers)
	for caller := range callers {
		bodies[caller] = make([][]byte, callbackRounds)
		for r := range callbackRounds {
			bodies[caller][r] = marshal(b, body(caller, r))
		}
	}

	return bodies
}

// withPersistence runs cell at each concurrency, with persistence off and
// then on.
func withPersistence(b *testing.B, cell func(b *testing.B, eng func(*stepfunctions.Provider) gateway.Dirtier,
	callers int),
) {
	for _, persisted := range []bool{false, true} {
		for _, callers := range callbackConcurrency {
			name := fmt.Sprintf("concurrency=%d", callers)
			if persisted {
				name = "persist=on/" + name
			}

			b.Run(name, func(b *testing.B) {
				cell(b, func(p *stepfunctions.Provider) gateway.Dirtier {
					if !persisted {
						return nil
					}

					return benchEngine(b, p)
				}, callers)
			})
		}
	}
}

// rounds times call made by each caller with its body of the round, running
// refill, untimed, after each round and once before the first.
func rounds(b *testing.B, h http.Handler, op string, bodies [][][]byte, refill func()) {
	b.Helper()

	callers := len(bodies)
	sinks := sinksFor(callers)

	refill()

	round := 0

	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(callers, func(caller int) error { return send(h, sinks[caller], op, bodies[caller][round]) })
		require.NoError(b, err)

		round++
		if round == callbackRounds {
			b.StopTimer()
			refill()

			round = 0

			b.StartTimer()
		}
	}
}

// sendFor serves one call of op with body that must answer 200, and decodes
// its answer into out. It is safe to call from any goroutine.
func sendFor(h http.Handler, op string, body []byte, out any) error {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, benchEndpoint, bytes.NewReader(body))
	req.Header = http.Header{
		"Authorization": {benchAuth},
		"Content-Type":  {amzJSON10},
		"X-Amz-Target":  {"AWSStepFunctions." + op},
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		return fmt.Errorf("%s answered %d: %s", op, rec.Code, rec.Body.String())
	}

	err := json.Unmarshal(rec.Body.Bytes(), out)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}

	return nil
}

// BenchmarkCreateActivity creates a new activity on each call.
func BenchmarkCreateActivity(b *testing.B) {
	withPersistence(b, func(b *testing.B, eng func(*stepfunctions.Provider) gateway.Dirtier, callers int) {
		p := stepfunctions.New(nil)
		h := handlerFor(b, p, eng(p))
		bodies := roundBodies(b, callers, func(caller, r int) obj { return obj{kName: fmt.Sprintf("a-%d-%d", caller, r)} })

		rounds(b, h, opCreateActivity, bodies, func() { p.Reset("", "") })
	})
}

// BenchmarkDeleteActivity deletes an activity that is there on each call.
func BenchmarkDeleteActivity(b *testing.B) {
	withPersistence(b, func(b *testing.B, eng func(*stepfunctions.Provider) gateway.Dirtier, callers int) {
		p := stepfunctions.New(nil)
		h := handlerFor(b, p, eng(p))
		creates := roundBodies(b, callers, func(caller, r int) obj { return obj{kName: fmt.Sprintf("a-%d-%d", caller, r)} })
		deletes := roundBodies(b, callers, func(caller, r int) obj {
			return obj{kActivityArn: activityPrefix + fmt.Sprintf("a-%d-%d", caller, r)}
		})

		rounds(b, h, "DeleteActivity", deletes, func() {
			for _, bodies := range creates {
				for _, body := range bodies {
					require.NoError(b, send(h, newSink(), opCreateActivity, body))
				}
			}
		})
	})
}

// BenchmarkDescribeActivity reads one activity back, every caller the same.
func BenchmarkDescribeActivity(b *testing.B) {
	for _, callers := range callbackConcurrency {
		b.Run(fmt.Sprintf("concurrency=%d", callers), func(b *testing.B) {
			h := handlerFor(b, stepfunctions.New(nil), nil)
			require.NoError(b, send(h, newSink(), opCreateActivity, marshal(b, obj{kName: activityWork})))

			benchSame(b, h, "DescribeActivity", marshal(b, obj{kActivityArn: activityPrefix + activityWork}), callers)
		})
	}
}

// BenchmarkListActivities lists 10 activities, or 100, a full page.
func BenchmarkListActivities(b *testing.B) {
	for _, count := range []int{10, 100} {
		for _, callers := range callbackConcurrency {
			b.Run(fmt.Sprintf("activities=%d/concurrency=%d", count, callers), func(b *testing.B) {
				h := handlerFor(b, stepfunctions.New(nil), nil)
				for i := range count {
					require.NoError(b, send(h, newSink(), opCreateActivity, marshal(b, obj{kName: fmt.Sprintf("a-%d", i)})))
				}

				benchSame(b, h, "ListActivities", marshal(b, obj{}), callers)
			})
		}
	}
}

// benchSame times op with body, the same for every caller and every call.
func benchSame(b *testing.B, h http.Handler, op string, body []byte, callers int) {
	b.Helper()

	sinks := sinksFor(callers)

	b.ReportAllocs()

	for b.Loop() {
		require.NoError(b, fanOut(callers, func(caller int) error { return send(h, sinks[caller], op, body) }))
	}
}

// BenchmarkGetActivityTask takes a task that is queued, or finds none. The
// cell with none would wait the minute GetActivityTask waits for one, so it
// runs on a provider that is shutting down, which ends the wait at once: it
// times the lookup and the wait's set up and tear down.
func BenchmarkGetActivityTask(b *testing.B) {
	for _, callers := range callbackConcurrency {
		b.Run(fmt.Sprintf("task=ready/concurrency=%d", callers), func(b *testing.B) {
			p := stepfunctions.New(nil)
			b.Cleanup(func() { p.Close(b.Context()) })

			h := handlerFor(b, p, nil)
			arn := activityPrefix + activityWork
			create := marshal(b, obj{kName: activityWork})
			starts := roundBodies(b, callers, func(int, int) obj {
				return obj{kStateMachineArn: arnPrefix + "act", kInput: `{"in":1}`}
			})
			gets := roundBodies(b, callers, func(int, int) obj { return obj{kActivityArn: arn} })

			rounds(b, h, opGetTask, gets, func() {
				p.Reset("", "")
				require.NoError(b, send(h, newSink(), opCreate,
					marshal(b, obj{kName: "act", kDefinition: activityTask(arn), kRoleArn: role})))
				require.NoError(b, send(h, newSink(), opCreateActivity, create))
				require.NoError(b, fanOut(callers, func(caller int) error {
					for _, body := range starts[caller] {
						err := send(h, newSink(), opStart, body)
						if err != nil {
							return err
						}
					}

					return nil
				}))

				for stepfunctions.QueuedActivityTasks(p, benchAccount, benchRegion, arn) < callers*callbackRounds {
					runtime.Gosched()
				}
			})
		})

		b.Run(fmt.Sprintf("task=none-shutdown/concurrency=%d", callers), func(b *testing.B) {
			p := stepfunctions.New(nil)
			h := handlerFor(b, p, nil)
			require.NoError(b, send(h, newSink(), opCreateActivity, marshal(b, obj{kName: activityWork})))
			p.Shutdown()

			benchSame(b, h, opGetTask, marshal(b, obj{kActivityArn: activityPrefix + activityWork}), callers)
		})
	}
}

// tokenSource is a provider serving a function that hands each task token it
// is invoked with to tokens.
type tokenSource struct {
	p      *stepfunctions.Provider
	h      http.Handler
	tokens chan string
}

func newTokenSource(b *testing.B, definition string, buffer int) *tokenSource {
	b.Helper()

	t := &tokenSource{p: stepfunctions.New(nil), tokens: make(chan string, buffer)}
	b.Cleanup(func() { t.p.Close(b.Context()) })

	t.h = tasksHandler(b, t.p, map[string]fakeFunction{fnARN: func(payload []byte) (int, string, string) {
		var in struct {
			Token string `json:"token"`
		}

		if json.Unmarshal(payload, &in) != nil || in.Token == "" {
			return http.StatusBadRequest, "", "{}"
		}

		t.tokens <- in.Token

		return http.StatusOK, "", "{}"
	}})
	require.NoError(b, send(t.h, newSink(), opCreate,
		marshal(b, obj{kName: "cb", kDefinition: definition, kRoleArn: role})))

	return t
}

// waiting starts n executions and returns the task token each waits on.
func (t *tokenSource) waiting(b *testing.B, n int) []string {
	b.Helper()

	body := marshal(b, obj{kStateMachineArn: arnPrefix + "cb", kInput: `{}`})
	for range n {
		require.NoError(b, send(t.h, newSink(), opStart, body))
	}

	tokens := make([]string, n)
	for i := range tokens {
		tokens[i] = <-t.tokens
	}

	return tokens
}

// BenchmarkSendTask answers a waiting task with SendTaskSuccess or
// SendTaskFailure, each call a task of its own, or beats its heartbeat with
// SendTaskHeartbeat, each caller the same task on every call.
func BenchmarkSendTask(b *testing.B) {
	answers := []struct {
		name, op string
		body     func(token string) obj
	}{
		{"success", opSendSuccess, func(token string) obj { return obj{kTaskToken: token, kOutput: taskAnswer} }},
		{"failure", opSendFailure, func(token string) obj { return obj{kTaskToken: token, kError: "E", kCause: "c"} }},
	}

	for _, a := range answers {
		for _, callers := range callbackConcurrency {
			b.Run(fmt.Sprintf("op=%s/concurrency=%d", a.name, callers), func(b *testing.B) {
				t := newTokenSource(b, heartbeatTask, callers*callbackRounds)
				bodies := make([][][]byte, callers)

				rounds(b, t.h, a.op, bodies, func() {
					t.p.Reset("", "")
					require.NoError(b, send(t.h, newSink(), opCreate,
						marshal(b, obj{kName: "cb", kDefinition: heartbeatTask, kRoleArn: role})))

					tokens := t.waiting(b, callers*callbackRounds)
					for caller := range callers {
						bodies[caller] = make([][]byte, callbackRounds)
						for r := range callbackRounds {
							bodies[caller][r] = marshal(b, a.body(tokens[caller*callbackRounds+r]))
						}
					}
				})
			})
		}
	}

	for _, callers := range callbackConcurrency {
		b.Run(fmt.Sprintf("op=heartbeat/concurrency=%d", callers), func(b *testing.B) {
			t := newTokenSource(b, heartbeatTask, callers)
			tokens := t.waiting(b, callers)
			sinks := sinksFor(callers)
			bodies := make([][]byte, callers)

			for caller := range callers {
				bodies[caller] = marshal(b, obj{kTaskToken: tokens[caller]})
			}

			b.ReportAllocs()

			for b.Loop() {
				require.NoError(b, fanOut(callers, func(caller int) error {
					return send(t.h, sinks[caller], opSendHeartbeat, bodies[caller])
				}))
			}
		})
	}
}

// BenchmarkCallbackTask runs a standard machine of one Task state to its end
// on each call: StartExecution, the task token or the activity task taken,
// SendTaskSuccess, and the wait for the execution to end. The task axis is a
// lambda:invoke.waitForTaskToken whose function hands over the token, and an
// activity polled with GetActivityTask.
func BenchmarkCallbackTask(b *testing.B) {
	activity := activityPrefix + activityWork
	tasks := []struct {
		name, definition string
	}{
		{"wait-for-token", heartbeatTask},
		// The activity is handed the whole input, which syncInputs size.
		{"activity", `{"StartAt":"A","States":{"A":{"Type":"Task","Resource":"` + activity + `","End":true}}}`},
	}

	for _, task := range tasks {
		for _, in := range syncInputs {
			for _, callers := range callbackConcurrency {
				name := fmt.Sprintf("task=%s/input=%s/concurrency=%d", task.name, in.name, callers)

				b.Run(name, func(b *testing.B) { benchCallback(b, task.definition, activity, in.input, callers) })
			}
		}
	}
}

func benchCallback(b *testing.B, definition, activity, input string, callers int) {
	t := newTokenSource(b, definition, callers)
	require.NoError(b, send(t.h, newSink(), opCreateActivity, marshal(b, obj{kName: activityWork})))

	starts := roundBodies(b, callers, func(caller, r int) obj {
		return obj{kStateMachineArn: arnPrefix + "cb", kName: fmt.Sprintf("e-%d-%d", caller, r), kInput: input}
	})
	poll := marshal(b, obj{kActivityArn: activity})
	sinks := sinksFor(callers)
	round := 0

	// token is the task token of a task that waits, any caller's: the one the
	// function was handed, or the activity's.
	token := func() (string, error) {
		if definition == heartbeatTask {
			return <-t.tokens, nil
		}

		var out struct {
			TaskToken string `json:"taskToken"`
		}

		err := sendFor(t.h, opGetTask, poll, &out)
		if err == nil && out.TaskToken == "" {
			err = errors.New("GetActivityTask answered no task")
		}

		return out.TaskToken, err
	}

	b.SetBytes(int64(len(input) * callers))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(callers, func(caller int) error {
			err := send(t.h, sinks[caller], opStart, starts[caller][round])
			if err != nil {
				return err
			}

			tok, err := token()
			if err != nil {
				return err
			}

			answer, err := json.Marshal(obj{kTaskToken: tok, kOutput: taskAnswer})
			if err != nil {
				return fmt.Errorf("answer: %w", err)
			}

			err = send(t.h, sinks[caller], opSendSuccess, answer)
			if err != nil {
				return err
			}

			stepfunctions.AwaitExecution(t.p, benchAccount, benchRegion,
				execPrefix+fmt.Sprintf("cb:e-%d-%d", caller, round))

			return nil
		})
		require.NoError(b, err)

		round++
		if round == callbackRounds {
			b.StopTimer()
			t.p.Reset("", "")
			require.NoError(b, send(t.h, newSink(), opCreate, marshal(b, obj{
				kName: "cb", kDefinition: definition,
				kRoleArn: role,
			})))
			require.NoError(b, send(t.h, newSink(), opCreateActivity, marshal(b, obj{kName: activityWork})))

			round = 0

			b.StartTimer()
		}
	}
}
