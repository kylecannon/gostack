package stepfunctions_test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// The execution matrix (docs/standards.md, "Benchmarks"): StartSyncExecution
// of an express machine through the real gateway handler, which runs the
// whole program before it answers, so ns/op is the interpreter's cost of one
// execution and the call around it. Sub-benchmark names carry the axes, for
// example
//
//	BenchmarkStartSyncExecution/machine=map32/input=16KiB/concurrency=16
//
// The machine axis is the state types: one Pass state, a chain of 32 Pass
// states, a Choice into a Wait of 0 seconds, a Parallel of 4 branches, an
// inline Map over the 32 items of the input, and a distributed Map over the
// same items, which keeps a map run and records no events per item. The input axis is the size of
// the execution input, which every state's events copy. At concurrency 16 one
// iteration is 16 simultaneous executions, so ns/op is per sixteen.
//
// syncBudget is the most input bytes one iteration of a cell runs through the
// states of its machine, the cells over it being left out at concurrency 16.
// On a 10-core Mac the chain of 32 states over 16 KiB took 1.9 ms alone and
// one Pass state over 16 KiB 1.8 ms at 16 callers, the largest cells kept.
const syncBudget = 512 << 10

// syncMachines are the machines of the matrix and how many states each runs.
var syncMachines = []struct {
	name, definition string
	states           int
}{
	{"pass", passResult, 1},
	{"chain32", chain32(), 32},
	{"choice", `{"StartAt":"C","States":{"C":{"Type":"Choice","Choices":[{"Variable":"$.go","BooleanEquals":true,
		"Next":"W"}],"Default":"F"},"F":{"Type":"Fail"},"W":{"Type":"Wait","Seconds":0,"End":true}}}`, 2},
	{"parallel4", parallel4(), 5},
	{"map32", `{"StartAt":"M","States":{"M":{"Type":"Map","ItemsPath":"$.items","ResultPath":null,"End":true,
		"ItemProcessor":{"ProcessorConfig":{"Mode":"INLINE"},"StartAt":"I","States":{"I":{"Type":"Pass",
		"End":true}}}}}}`, 33},
	{"distributed32", `{"StartAt":"M","States":{"M":{"Type":"Map","ItemsPath":"$.items","ResultPath":null,"End":true,
		"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"EXPRESS"},"StartAt":"I",
		"States":{"I":{"Type":"Pass","End":true}}}}}}`, 33},
}

// syncInputs are the execution inputs: a few fields, and a padded one near
// 16 KiB. Both carry the fields the machines read.
var syncInputs = []struct {
	name, input string
}{
	{"small", syncInput(0)},
	{"16KiB", syncInput(16 << 10)},
}

func syncInput(pad int) string {
	items := make([]string, 32)
	for i := range items {
		items[i] = strconv.Itoa(i)
	}

	return `{"go":true,"items":[` + strings.Join(items, ",") + `],"pad":"` + strings.Repeat("x", pad) + `"}`
}

func chain32() string {
	var b strings.Builder

	b.WriteString(`{"StartAt":"S0","States":{`)

	for i := range 31 {
		b.WriteString(`"S` + strconv.Itoa(i) + `":{"Type":"Pass","Next":"S` + strconv.Itoa(i+1) + `"},`)
	}

	b.WriteString(`"S31":{"Type":"Pass","End":true}}}`)

	return b.String()
}

func parallel4() string {
	branches := make([]string, 4)
	for i := range branches {
		branches[i] = `{"StartAt":"B","States":{"B":{"Type":"Pass","Result":` + strconv.Itoa(i) + `,"End":true}}}`
	}

	return `{"StartAt":"P","States":{"P":{"Type":"Parallel","ResultPath":"$.p","End":true,"Branches":[` +
		strings.Join(branches, ",") + `]}}}`
}

// BenchmarkStartSyncExecution runs an express machine to its end on each
// call, across the machine, input and concurrency axes.
func BenchmarkStartSyncExecution(b *testing.B) {
	for _, m := range syncMachines {
		for _, in := range syncInputs {
			for _, workers := range []int{1, 16} {
				if workers > 1 && len(in.input)*m.states*workers > syncBudget {
					continue
				}

				name := fmt.Sprintf("machine=%s/input=%s/concurrency=%d", m.name, in.name, workers)

				b.Run(name, func(b *testing.B) { benchSync(b, m.definition, in.input, workers) })
			}
		}
	}
}

func benchSync(b *testing.B, definition, input string, workers int) {
	p := stepfunctions.New(nil)
	h := handlerFor(b, p, nil)

	require.NoError(b, send(h, newSink(), opCreate,
		marshal(b, obj{kName: "sync", kDefinition: definition, kRoleArn: role, kType: express})))

	body := marshal(b, obj{kStateMachineArn: arnPrefix + "sync", kInput: input})
	sinks := make([]*sink, workers)

	for worker := range workers {
		sinks[worker] = newSink()
	}

	b.SetBytes(int64(len(input) * workers))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(workers, func(worker int) error {
			return send(h, sinks[worker], opStartSync, body)
		})
		require.NoError(b, err)
	}
}
