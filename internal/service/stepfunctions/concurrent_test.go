package stepfunctions_test

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// TestConcurrentChanges runs creates, updates, publishes, aliases, tags and
// deletes of separate machines and of one shared machine at once, with
// snapshots and lists beside them. Every operation holds the State's one lock
// while it reads or writes; CreateStateMachine releases it while it checks the
// log group and the definition, and UpdateStateMachine while it checks the
// definition, and each takes it again. Run it under -race with -count.
//
// Each shared create must answer with the one machine, and the shared
// machine's versions must be numbered 1..n with no number used twice.
func TestConcurrentChanges(t *testing.T) {
	const (
		writers = 8
		rounds  = 10
	)

	p := stepfunctions.New(nil)
	c := newClient(t, p)

	var wg sync.WaitGroup

	shared := make([]any, writers)

	// The reader lists the shared machine's versions, so it starts once the
	// first create of that machine has answered.
	created := make(chan struct{})

	var once sync.Once

	for w := range writers {
		wg.Go(func() {
			// A writer that fails before its create answers still frees the reader.
			defer once.Do(func() { close(created) })

			shared[w] = c.create(nameShared, nil)[kStateMachineArn]

			once.Do(func() { close(created) })

			own := c.createARN(fmt.Sprintf("own-%d", w), obj{kPublish: true})
			for r := range rounds {
				c.ok(opUpdate, obj{
					kStateMachineArn: arnPrefix + nameShared, kRoleArn: fmt.Sprintf("%s-%d-%d", role, w, r), kPublish: true,
				})
				c.ok(opTag, obj{kResourceArn: own, kTags: []obj{{kKey: "r", kValue: strconv.Itoa(r)}}})
				c.ok(opCreateAlias, obj{kName: fmt.Sprintf("a%d", r), kRoutingConfiguration: []obj{
					{kStateMachineVersionArn: own + ":1", kWeight: 100},
				}})
			}

			c.ok(opDelete, obj{kStateMachineArn: own})
		})
	}

	wg.Go(func() {
		<-created

		for range rounds {
			var buf bytes.Buffer
			require.NoError(t, p.Snapshot(&buf))
			c.ok(opList, obj{})
			c.ok(opListVersions, obj{kStateMachineArn: arnPrefix + nameShared})
		}
	})

	wg.Wait()

	for _, arn := range shared {
		require.Equal(t, arnPrefix+nameShared, arn)
	}

	machines := list(t, c.ok(opList, obj{}), "stateMachines")
	require.Equal(t, []any{nameShared}, field(machines, kName))

	versions := field(list(t, c.ok(opListVersions, obj{kStateMachineArn: arnPrefix + nameShared}), "stateMachineVersions"),
		kStateMachineVersionArn)
	require.Len(t, versions, writers*rounds)

	seen := map[any]bool{}
	for _, v := range versions {
		require.False(t, seen[v], "version %v twice", v)
		seen[v] = true
	}

	for n := 1; n <= writers*rounds; n++ {
		require.True(t, seen[fmt.Sprintf("%sshared:%d", arnPrefix, n)], "version %d missing", n)
	}
}

// TestConcurrentExecutions starts, stops and reads STANDARD and EXPRESS
// executions, among them a distributed Map, a retry and a Parallel state a
// stop finds mid-run, and updates the map runs of the distributed one, while
// Reset empties the State and snapshots read it. The lock order is the State's
// lock, then an execution's own: StartExecution reads a run's status under the
// State's lock, and a run never takes the State's lock while it holds its own,
// since an EXPRESS run's drop goes through OnEnd once the run has released it.
// Reset and UpdateMapRun collect the runs under the State's lock and stop or
// change them after releasing it. Run it under -race with -count.
//
// synctest.Test returning is the leak and shutdown proof: it fails while a
// goroutine of the bubble is still blocked, so no run, timer or Wait outlives
// the final Reset.
func TestConcurrentExecutions(t *testing.T) {
	const (
		workers = 4
		rounds  = 8
		waiting = `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":1,"End":true}}}`
		// distributed runs its items one at a time, each waiting a second.
		distributed = `{"StartAt":"M","States":{"M":{"Type":"Map","ItemsPath":"$.items","MaxConcurrency":1,
			"ToleratedFailureCount":5,"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},
			"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":1,"End":true}}},"End":true}}}`
		// retried fails each attempt, as no Task integration runs, and
		// retries after a second, then two.
		retried = `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::sqs:sendMessage",
			"Retry":[{"ErrorEquals":["States.ALL"],"IntervalSeconds":1,"MaxAttempts":2}],"End":true}}}`
		// parallel waits in both branches, where a stop finds it.
		parallel = `{"StartAt":"P","States":{"P":{"Type":"Parallel","End":true,"Branches":[
			{"StartAt":"A","States":{"A":{"Type":"Wait","Seconds":1,"End":true}}},
			{"StartAt":"B","States":{"B":{"Type":"Wait","Seconds":2,"End":true}}}]}}}`
	)

	synctest.Test(t, func(t *testing.T) {
		p := stepfunctions.New(nil)
		l := &local{t: t, h: handlerFor(t, p, nil)}
		standard := l.machine("std", allStates, nil)
		fast := l.machine("fast", passResult, obj{kType: express})
		slow := l.machine("slow", waiting, obj{kType: express})
		others := []string{
			l.machine("distributed", distributed, nil), l.machine("retried", retried, nil),
			l.machine("parallel", parallel, nil),
		}

		// answered fails a call that answered other than 200 or 400: after a
		// Reset, a machine or an execution may be gone.
		answered := func(op string, body obj) map[string]any {
			status, out := l.call(targetSFN, op, body)
			require.Contains(t, []int{http.StatusOK, http.StatusBadRequest}, status, "%s: %v", op, out)

			return out
		}

		var wg sync.WaitGroup

		for w := range workers {
			wg.Go(func() {
				for r := range rounds {
					out := answered(opStart, obj{kStateMachineArn: standard, kInput: `{"items":[1,2],"go":true}`})
					answered(opStart, obj{kStateMachineArn: slow, kInput: `{}`})
					answered(opStartSync, obj{kStateMachineArn: fast, kInput: `{}`})

					other, _ := answered(opStart, obj{
						kStateMachineArn: others[(w+r)%len(others)], kInput: `{"items":[1,2,3]}`,
					})[kExecutionArn].(string)

					time.Sleep(time.Duration(100*(w+r)) * time.Millisecond)

					started, _ := out[kExecutionArn].(string)

					for _, exec := range []string{started, other} {
						if exec == "" {
							continue
						}

						if (w+r)%2 == 0 {
							answered(opStop, obj{kExecutionArn: exec})
						}

						answered(opDescribeExec, obj{kExecutionArn: exec})
						answered(opHistory, obj{kExecutionArn: exec})
						updateMapRuns(answered, exec, obj{kMaxConcurrency: (w + r) % 4, kToleratedCount: r})
					}

					answered(opListExec, obj{kStateMachineArn: standard})
				}
			})
		}

		wg.Go(func() {
			for range 3 {
				time.Sleep(700 * time.Millisecond)
				p.Reset("", "")

				var buf bytes.Buffer
				require.NoError(t, p.Snapshot(&buf))
			}
		})

		wg.Wait()
		p.Reset("", "")
	})
}

// updateMapRuns updates every map run ListMapRuns answers for exec with
// settings, through call.
func updateMapRuns(call func(op string, body obj) map[string]any, exec string, settings obj) {
	runs, _ := call(opListMapRuns, obj{kExecutionArn: exec})[kMapRuns].([]any)
	for _, run := range runs {
		item, _ := run.(map[string]any)

		body := maps.Clone(settings)
		body[kMapRunArn] = item[kMapRunArn]
		call(opUpdateMapRun, body)
	}
}

// TestConcurrentUpdateAndRecreate updates one machine to a definition only a
// STANDARD machine accepts while another goroutine deletes it and creates it
// again as STANDARD or EXPRESS. UpdateStateMachine checks the definition with
// no lock held, so an update can find an EXPRESS machine where it checked a
// STANDARD one: it must check again and refuse, never store the definition.
// Each update answers 200, StateMachineDoesNotExist or InvalidDefinition.
func TestConcurrentUpdateAndRecreate(t *testing.T) {
	const (
		updaters = 4
		rounds   = 40
		name     = "recreated"
		syncTask = `{"StartAt":"T","States":{"T":{"Type":"Task",` +
			`"Resource":"arn:aws:states:::states:startExecution.sync:2","End":true}}}`
	)

	c := newClient(t, stepfunctions.New(nil))
	arn := c.createARN(name, nil)

	var wg sync.WaitGroup

	for range updaters {
		wg.Go(func() {
			for range rounds {
				status, out := c.call("AWSStepFunctions", opUpdate, obj{kStateMachineArn: arn, kDefinition: syncTask})
				if status != http.StatusOK {
					require.Contains(t, []any{"StateMachineDoesNotExist", "InvalidDefinition"}, out["__type"], "%v", out)
				}
			}
		})
	}

	wg.Go(func() {
		for r := range rounds {
			described := c.ok(opDescribe, obj{kStateMachineArn: arn})
			if described[kType] == express {
				require.NotEqual(t, syncTask, described[kDefinition], "an EXPRESS machine took a .sync task")
			}

			c.ok(opDelete, obj{kStateMachineArn: arn})

			kind := "STANDARD"
			if r%2 == 0 {
				kind = express
			}

			c.create(name, obj{kType: kind})
		}
	})

	wg.Wait()
}
