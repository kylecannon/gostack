package stepfunctions_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
	"github.com/stretchr/testify/require"
)

// The Step Functions benchmark matrix (docs/standards.md, "Benchmarks"):
// CreateStateMachine and DescribeStateMachine through the real gateway
// handler, with no network between, and the snapshot and restore of a region.
// Sub-benchmark names carry the axes, for example
//
//	BenchmarkCreateStateMachine/persist=on/definition=64KiB/publish=true/concurrency=16
//
// The payload axis is the definition: one Pass state, about 64 KiB of chained
// Pass states, and AWS's largest, 1 MiB. Creating validates the whole
// definition, so its time grows with the states. At concurrency 16 one
// iteration is 16 simultaneous calls, so ns/op is per sixteen calls.
// DescribeStateMachine never marks the state dirty, so it carries no
// persistence axis.

const (
	benchEndpoint = "http://localhost:4566/"
	benchAuth     = "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/states/aws4_request, " +
		"SignedHeaders=host, Signature=x"
	// benchKeep is how many definition bytes a create cell keeps before it
	// empties the state, untimed, so a long run does not grow the heap
	// without bound.
	benchKeep = 64 << 20
	// createBudget is the most definition bytes one iteration of a create
	// cell sends. On a 10-core Mac a create of 64 KiB took 1.5 ms alone and
	// 5 ms at 16 callers, of 1 MiB 22 ms alone, so it keeps 64 KiB at one
	// caller and leaves out the rest of the 64 KiB and 1 MiB cells.
	createBudget = 512 << 10
	// describeBudget is the most definition bytes one iteration of a describe
	// cell reads back.
	describeBudget = 4 << 20
)

var (
	benchConcurrency = []int{1, 16, 64}
	// benchDefinitions are the definition sizes, a single state and chains of
	// Pass states near 64 KiB and near 1 MiB, AWS's limit.
	benchDefinitions = []struct {
		name string
		size int
	}{{"small", 0}, {"64KiB", 64 << 10}, {"1MiB", 1<<20 - 1<<10}}
)

// chain is a definition of Pass states, each naming the next, that is at most
// size bytes and no smaller than one state.
func chain(size int) string {
	const head, tail = `{"StartAt":"S0","States":{`, `"Sx":{"Type":"Succeed"}}}`

	var b strings.Builder

	b.WriteString(head)

	for i := 0; ; i++ {
		state := `"S` + strconv.Itoa(i) + `":{"Type":"Pass","Next":"S` + strconv.Itoa(i+1) + `"},`
		if i > 0 && b.Len()+len(state)+len(tail)+len(`"S":{"Type":"Pass","Next":"Sx"},`)+8 > size {
			b.WriteString(`"S` + strconv.Itoa(i) + `":{"Type":"Pass","Next":"Sx"},`)

			break
		}

		b.WriteString(state)
	}

	b.WriteString(tail)

	return b.String()
}

// sink is a ResponseWriter that keeps the status and drops the body.
type sink struct {
	header http.Header
	status int
}

func newSink() *sink { return &sink{header: http.Header{}, status: http.StatusOK} }

func (s *sink) Header() http.Header { return s.header }

func (s *sink) WriteHeader(status int) { s.status = status }

func (*sink) Write(p []byte) (int, error) { return len(p), nil }

// send serves one call of op with body and fails on any answer but 200.
func send(h http.Handler, w *sink, op string, body []byte) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, benchEndpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build %s: %w", op, err)
	}

	req.Header = http.Header{
		"Authorization": {benchAuth},
		"Content-Type":  {amzJSON10},
		"X-Amz-Target":  {"AWSStepFunctions." + op},
	}
	w.status = http.StatusOK
	clear(w.header)
	h.ServeHTTP(w, req)

	if w.status != http.StatusOK {
		return fmt.Errorf("%s answered %d", op, w.status)
	}

	return nil
}

// marshal is body as JSON, which fails the benchmark when it cannot be.
func marshal(b *testing.B, body any) []byte {
	b.Helper()

	raw, err := json.Marshal(body)
	require.NoError(b, err)

	return raw
}

// fanOut runs fn once on each of workers goroutines and returns the first error.
func fanOut(workers int, fn func(worker int) error) error {
	errs := make([]error, workers)

	var wg sync.WaitGroup

	for worker := range workers {
		wg.Go(func() { errs[worker] = fn(worker) })
	}

	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	return nil
}

// createCell is one cell of the CreateStateMachine matrix.
type createCell struct {
	persisted  bool
	definition string
	publish    bool
	workers    int
}

// BenchmarkCreateStateMachine creates a new machine on each call, publishing
// its first version or not, across the definition axis, with persistence off
// and then on.
func BenchmarkCreateStateMachine(b *testing.B) {
	for _, persisted := range []bool{false, true} {
		for _, def := range benchDefinitions {
			definition := chain(def.size)

			for _, publish := range []bool{false, true} {
				for _, workers := range benchConcurrency {
					if len(definition)*workers > createBudget {
						continue
					}

					name := fmt.Sprintf("definition=%s/publish=%t/concurrency=%d", def.name, publish, workers)
					if persisted {
						name = "persist=on/" + name
					}

					b.Run(name, func(b *testing.B) {
						benchCreate(b, createCell{persisted, definition, publish, workers})
					})
				}
			}
		}
	}

	// Definitions whose states retry: the validator then walks the text for
	// retriers, which the chains above never hold and so never walk. Near
	// 64 KiB, one create took 1 ms on a 10-core Mac.
	for _, def := range []struct {
		name string
		size int
	}{{"retries-small", 0}, {"retries-64KiB", 12 << 10}} {
		b.Run("definition="+def.name+"/publish=false/concurrency=1", func(b *testing.B) {
			benchCreate(b, createCell{definition: retries(def.size), workers: 1})
		})
	}
}

// retries is chain(size) with each Pass state a Task with a retrier whose
// fields are all set, about five times as large: chain(12 KiB) is near 64 KiB.
func retries(size int) string {
	return strings.ReplaceAll(chain(size), `"Type":"Pass",`,
		`"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Retry":[{"ErrorEquals":["States.ALL"],`+
			`"IntervalSeconds":1,"MaxAttempts":3,"MaxDelaySeconds":5,"BackoffRate":2}],`)
}

func benchCreate(b *testing.B, cell createCell) {
	p := stepfunctions.New(nil)

	// The persisted rows go through a real engine whose save is an hour away,
	// so they measure what a create adds by marking the state dirty, not the
	// save.
	var eng gateway.Dirtier
	if cell.persisted {
		eng = benchEngine(b, p)
	}

	h := handlerFor(b, p, eng)
	sinks := make([]*sink, cell.workers)

	for worker := range cell.workers {
		sinks[worker] = newSink()
	}

	// Each call names a machine of its own, so each is a create, never the
	// idempotent answer with the machine already there. The bodies are built
	// before the timer runs: round r of worker w names m-w-r.
	const rounds = 256

	bodies := make([][][]byte, cell.workers)
	for worker := range cell.workers {
		bodies[worker] = make([][]byte, rounds)
		for r := range rounds {
			bodies[worker][r] = marshal(b, obj{
				kName: fmt.Sprintf("m-%d-%d", worker, r), kDefinition: cell.definition, kRoleArn: role,
				kPublish: cell.publish,
			})
		}
	}

	round, kept := 0, 0

	b.SetBytes(int64(len(cell.definition) * cell.workers))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(cell.workers, func(worker int) error {
			return send(h, sinks[worker], opCreate, bodies[worker][round])
		})
		require.NoError(b, err)

		round++
		kept += len(cell.definition) * cell.workers

		if round == rounds || kept > benchKeep {
			b.StopTimer()
			p.Reset("", "")
			round, kept = 0, 0
			b.StartTimer()
		}
	}
}

// benchEngine is a persistence engine for p whose save is an hour away, so a
// persisted cell measures what marking the state dirty adds, not the save.
func benchEngine(b *testing.B, p *stepfunctions.Provider) *persist.Engine {
	b.Helper()

	engine := persist.New(persist.Config{
		PersistVarSet: true, BaseDir: b.TempDir(), Frequency: time.Hour,
		MountDetector: func(string) bool { return false },
	})
	engine.Register(sfnName, p.Registration().Persist)
	b.Cleanup(func() { require.NoError(b, engine.Close(context.Background())) })

	return engine
}

// BenchmarkDescribeStateMachine reads one machine back, each caller its own
// or all of them the same one, across the definition axis.
func BenchmarkDescribeStateMachine(b *testing.B) {
	for _, def := range benchDefinitions {
		definition := chain(def.size)

		for _, machine := range []string{machineOwn, nameShared} {
			for _, workers := range benchConcurrency {
				if len(definition)*workers > describeBudget {
					continue
				}

				name := fmt.Sprintf("definition=%s/machine=%s/concurrency=%d", def.name, machine, workers)

				b.Run(name, func(b *testing.B) { benchDescribe(b, definition, machine, workers) })
			}
		}
	}

	// A definition whose states read a variable: the first describe of each
	// machine parses it for its variable references, which the chains above
	// cannot spell and so never parse. benchDescribe describes once before
	// timing, so this cell is the steady state; BenchmarkVariableReferences
	// is the one-time parse.
	b.Run("definition=variables/machine=own/concurrency=1", func(b *testing.B) {
		benchDescribe(b, readsVariables(64<<10), machineOwn, 1)
	})
}

// readsVariables is chain(size) with each Pass state reading the variable v,
// about half as large again.
func readsVariables(size int) string {
	return strings.ReplaceAll(chain(size), `"Type":"Pass",`, `"Type":"Pass","Parameters":{"x.$":"$v"},`)
}

// machineOwn is the machine axis's value for a machine of each caller's own.
const machineOwn = "own"

// benchDescribe reads back a machine of definition, machine being machineOwn
// for one each caller or nameShared for one they all read.
func benchDescribe(b *testing.B, definition, machine string, workers int) {
	p := stepfunctions.New(nil)
	h := handlerFor(b, p, nil)

	bodies := make([][]byte, workers)
	sinks := make([]*sink, workers)

	for worker := range workers {
		name := nameShared
		if machine == machineOwn {
			name = machineOwn + "-" + strconv.Itoa(worker)
		}

		if worker == 0 || machine == machineOwn {
			body := marshal(b, obj{kName: name, kDefinition: definition, kRoleArn: role})
			require.NoError(b, send(h, newSink(), opCreate, body))
		}

		bodies[worker] = marshal(b, obj{kStateMachineArn: arnPrefix + name})
		sinks[worker] = newSink()
	}

	// One describe before timing reads each machine's variable references,
	// which a machine keeps, so the timed loop is the same from its first
	// iteration to its last whatever b.N is.
	for worker := range workers {
		require.NoError(b, send(h, sinks[worker], opDescribe, bodies[worker]))
	}

	b.SetBytes(int64(len(definition) * workers))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(workers, func(worker int) error {
			return send(h, sinks[worker], opDescribe, bodies[worker])
		})
		require.NoError(b, err)
	}
}

// BenchmarkVariableReferences is the parse the first describe of a machine
// runs for the variables its states read, across the definition axis: the
// cost a machine pays once, which BenchmarkDescribeStateMachine leaves out.
// The definitions are readsVariables, and chain for a definition that cannot
// spell a reference and so is not parsed.
//
// Cell left out: a 1 MiB definition that reads variables, 20 to 22 ms an
// operation in the --cpus 4 container pre-check (docs/standards.md,
// "Benchmarks"), over the 10 ms a gate cell may take; the 64 KiB cell covers
// the payload axis.
func BenchmarkVariableReferences(b *testing.B) {
	cells := []struct {
		name, definition string
	}{
		{"references=variables/definition=small", readsVariables(0)},
		{"references=variables/definition=64KiB", readsVariables(64 << 10)},
		{"references=none/definition=1MiB", chain(1<<20 - 1<<10)},
	}

	for _, cell := range cells {
		require.Less(b, len(cell.definition), 1<<20, cell.name)

		b.Run(cell.name, func(b *testing.B) {
			b.SetBytes(int64(len(cell.definition)))
			b.ReportAllocs()

			for b.Loop() {
				_ = asl.VariableReferences(cell.definition)
			}
		})
	}
}

// The persistence rows: the snapshot and restore of a region holding 10 or
// 300 machines of one small definition, each with one published version and
// an alias to it. On a 10-core Mac 1,000 machines took 3.1 ms to snapshot and
// 4.5 ms to restore, too close to the 8 ms a cell may take on a slower runner.

// snapshotSizes are the machines a snapshot and a restore run at.
var snapshotSizes = []int{10, 300}

// filled is a provider holding count machines, each with a version and an
// alias.
func filled(b *testing.B, count int) *stepfunctions.Provider {
	b.Helper()

	p := stepfunctions.New(nil)
	h := handlerFor(b, p, nil)

	for i := range count {
		name := "m-" + strconv.Itoa(i)
		require.NoError(b, send(h, newSink(), opCreate,
			marshal(b, obj{kName: name, kDefinition: passResult, kRoleArn: role, kPublish: true})))
		require.NoError(b, send(h, newSink(), opCreateAlias, marshal(b, obj{
			kName: aliasLive, kRoutingConfiguration: []obj{{kStateMachineVersionArn: arnPrefix + name + ":1", kWeight: 100}},
		})))
	}

	return p
}

// activitySizes are the activities a snapshot and a restore run at, a region
// holding nothing else.
var activitySizes = []int{10, 1000}

// withActivities is a provider holding count activities.
func withActivities(b *testing.B, count int) *stepfunctions.Provider {
	b.Helper()

	p := stepfunctions.New(nil)
	h := handlerFor(b, p, nil)

	for i := range count {
		require.NoError(b, send(h, newSink(), "CreateActivity", marshal(b, obj{kName: "a-" + strconv.Itoa(i)})))
	}

	return p
}

// snapshotCell is a provider a snapshot and a restore run on, by name.
type snapshotCell struct {
	name   string
	filled func(*testing.B) *stepfunctions.Provider
}

// snapshotCells are the machine counts, then the activity counts.
func snapshotCells() []snapshotCell {
	cells := make([]snapshotCell, 0, len(snapshotSizes)+len(activitySizes))

	for _, count := range snapshotSizes {
		cells = append(cells, snapshotCell{
			fmt.Sprintf("machines=%d", count),
			func(b *testing.B) *stepfunctions.Provider { return filled(b, count) },
		})
	}

	for _, count := range activitySizes {
		cells = append(cells, snapshotCell{
			fmt.Sprintf("activities=%d", count),
			func(b *testing.B) *stepfunctions.Provider { return withActivities(b, count) },
		})
	}

	return cells
}

func BenchmarkSnapshot(b *testing.B) {
	for _, cell := range snapshotCells() {
		b.Run(cell.name, func(b *testing.B) {
			p := cell.filled(b)

			var size bytes.Buffer
			require.NoError(b, p.Snapshot(&size))
			b.SetBytes(int64(size.Len()))
			b.ReportAllocs()

			for b.Loop() {
				require.NoError(b, p.Snapshot(io.Discard))
			}
		})
	}
}

func BenchmarkRestore(b *testing.B) {
	for _, cell := range snapshotCells() {
		b.Run(cell.name, func(b *testing.B) {
			var saved bytes.Buffer
			require.NoError(b, cell.filled(b).Snapshot(&saved))

			p := stepfunctions.New(nil)

			b.SetBytes(int64(saved.Len()))
			b.ReportAllocs()

			for b.Loop() {
				require.NoError(b, p.Restore(bytes.NewReader(saved.Bytes())))
			}
		})
	}
}
