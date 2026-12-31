package stepfunctions_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// The map run matrix (docs/standards.md, "Benchmarks"): UpdateMapRun of a run
// whose items wait, through the real gateway handler. Sub-benchmark names
// carry the axes, for example
//
//	BenchmarkUpdateMapRun/change=values/executions=1000/concurrency=16
//
// The change axis is an update that sets all three values and opens nothing,
// and one that raises the concurrency by one, which opens the item that waits
// next. The executions axis is how many executions the region holds, each with
// a map run of its own: the run an ARN names is looked for in all of them. At
// concurrency 16 one iteration is 16 simultaneous updates of the same run, so
// ns/op is per sixteen. Map runs are not persisted, so there is no persistence
// axis.

// waitingMap is a distributed Map state that runs one of its items at a time,
// each of which waits an hour.
const waitingMap = `{"StartAt":"M","States":{"M":{"Type":"Map","MaxConcurrency":1,
	"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"W",
	"States":{"W":{"Type":"Wait","Seconds":3600,"End":true}}},"End":true}}}`

// waitingMapRun starts count executions of waitingMap over the items on h and
// returns the ARN of the last one's map run, once it is there.
func waitingMapRun(b *testing.B, h http.Handler, count, items int) string {
	b.Helper()

	require.NoError(b, send(h, newSink(), opCreate,
		marshal(b, obj{kName: "m", kDefinition: waitingMap, kRoleArn: role})))

	start := marshal(b, obj{kStateMachineArn: arnPrefix + "m", kInput: numbers(items)})

	var execution struct {
		ARN string `json:"executionArn"`
	}

	for range count {
		require.NoError(b, sendFor(h, opStart, start, &execution))
	}

	runs := marshal(b, obj{kExecutionArn: execution.ARN})

	for {
		var out map[string][]map[string]any

		require.NoError(b, sendFor(h, opListMapRuns, runs, &out))

		if len(out[kMapRuns]) > 0 {
			arn, ok := out[kMapRuns][0][kMapRunArn].(string)
			require.True(b, ok)

			return arn
		}
	}
}

// BenchmarkUpdateMapRun updates a map run that is still going on each call.
func BenchmarkUpdateMapRun(b *testing.B) {
	for _, executions := range []int{1, 1000} {
		for _, callers := range callbackConcurrency {
			b.Run(fmt.Sprintf("change=values/executions=%d/concurrency=%d", executions, callers), func(b *testing.B) {
				p := stepfunctions.New(nil)
				b.Cleanup(func() { p.Close(b.Context()) })

				h := handlerFor(b, p, nil)
				arn := waitingMapRun(b, h, executions, 2)

				benchSame(b, h, opUpdateMapRun, marshal(b, obj{
					kMapRunArn: arn, kMaxConcurrency: 1, kToleratedCount: 5, kToleratedShare: 12.5,
				}), callers)
			})
		}
	}

	for _, callers := range callbackConcurrency {
		b.Run(fmt.Sprintf("change=opens-one/executions=1/concurrency=%d", callers), func(b *testing.B) {
			p := stepfunctions.New(nil)
			b.Cleanup(func() { p.Close(b.Context()) })

			h := handlerFor(b, p, nil)
			bodies := make([][][]byte, callers)

			rounds(b, h, opUpdateMapRun, bodies, func() {
				p.Reset("", "")

				updates := callers * callbackRounds
				arn := waitingMapRun(b, h, 1, updates+1)

				for caller := range callers {
					bodies[caller] = make([][]byte, callbackRounds)
					for r := range callbackRounds {
						bodies[caller][r] = marshal(b, obj{kMapRunArn: arn, kMaxConcurrency: r*callers + caller + 2})
					}
				}
			})
		})
	}
}
