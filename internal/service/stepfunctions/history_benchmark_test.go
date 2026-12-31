package stepfunctions_test

import (
	"fmt"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// historyItems makes the history of mapOfPasses 1,002 events long, which is
// just over the largest page.
const historyItems = 249

// BenchmarkGetExecutionHistory reads the history of an execution that has
// ended, 1,002 events, through the real gateway handler (docs/standards.md,
// "Benchmarks"). The page axis is what one call answers: the first 100 events,
// the 100 after them, the last 100 in reverse, and the whole history, which a
// request that names no maxResults gets. At concurrency 16 one iteration is 16
// simultaneous reads, so ns/op is per sixteen. For example
//
//	BenchmarkGetExecutionHistory/page=reverse/concurrency=16
func BenchmarkGetExecutionHistory(b *testing.B) {
	p := stepfunctions.New(nil)
	b.Cleanup(func() { p.Close(b.Context()) })

	h := handlerFor(b, p, nil)
	require.NoError(b, send(h, newSink(), opCreate,
		marshal(b, obj{kName: "m", kDefinition: mapOfPasses, kRoleArn: role})))
	require.NoError(b, send(h, newSink(), opStart,
		marshal(b, obj{kStateMachineArn: arnPrefix + "m", kName: "e", kInput: numbers(historyItems)})))

	exec := execPrefix + "m:e"
	stepfunctions.AwaitExecution(p, benchAccount, benchRegion, exec)

	var first struct {
		NextToken string `json:"nextToken"`
	}

	require.NoError(b, sendFor(h, opHistory, marshal(b, obj{kExecutionArn: exec, kMaxResults: 100}), &first))

	pages := []struct {
		name    string
		request obj
	}{
		{"first", obj{kExecutionArn: exec, kMaxResults: 100}},
		{"next", obj{kExecutionArn: exec, kMaxResults: 100, kNextToken: first.NextToken}},
		{"reverse", obj{kExecutionArn: exec, kMaxResults: 100, kReverseOrder: true}},
		{"whole", obj{kExecutionArn: exec}},
	}

	for _, page := range pages {
		for _, callers := range callbackConcurrency {
			b.Run(fmt.Sprintf("page=%s/concurrency=%d", page.name, callers), func(b *testing.B) {
				benchSame(b, h, opHistory, marshal(b, page.request), callers)
			})
		}
	}
}
