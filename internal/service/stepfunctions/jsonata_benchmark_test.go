package stepfunctions_test

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
	"github.com/stretchr/testify/require"
)

// The JSONata matrix (docs/standards.md, "Benchmarks"): StartSyncExecution of
// an express machine written in JSONata through the real gateway handler, so
// ns/op is the evaluation of the machine's expressions and the run around
// them. The definition's expressions are compiled at the first start, which
// is not timed; BenchmarkJSONataParse is that cost. Sub-benchmark names carry
// the axes, for example
//
//	BenchmarkJSONataState/state=condition/expression=1KiB/input=16KiB/concurrency=16
//
// The state axis is a Pass with Assign and Output, a Choice whose first
// Condition is false, a Task that calls a function with Arguments and shapes
// its result with Output, and a JSONPath Pass that hands a variable to the
// JSONata one. The expression axis is the length of the expression each of
// them evaluates, an array of sums over the input. The input axis is the size
// of the execution input, which an expression reads as engine values. At
// concurrency 16 one iteration is 16 simultaneous executions, so ns/op is per
// sixteen.
var jsonataStates = []struct {
	name string
	// definition is the machine, which evaluates the expression %[1]s.
	definition string
}{
	{"assign-output", jsonataMachine(`"A":{"Type":"Pass","Assign":{"x":"{%% %[1]s %%}"},` +
		`"Output":"{%% %[1]s %%}","End":true}`)},
	{"condition", jsonataMachine(`"A":{"Type":"Choice","Choices":[{"Condition":"{%% $count(%[1]s) = 0 %%}","Next":"F"},` +
		`{"Condition":"{%% $states.input.go %%}","Next":"S"}],"Default":"F"},"F":{"Type":"Fail"},"S":{"Type":"Succeed"}`)},
	{"arguments", jsonataMachine(`"A":{"Type":"Task","Resource":"` + fnARN + `","Arguments":{"v":"{%% %[1]s %%}"},` +
		`"Output":"{%% $states.result.v %%}","End":true}`)},
	{"mixed", `{"StartAt":"A","States":{"A":{"Type":"Pass","Assign":{"x.$":"$.items"},"Next":"B"},` +
		`"B":{"Type":"Pass","QueryLanguage":"JSONata","Output":"{%% [$sum($x), %[1]s] %%}","End":true}}}`},
}

// jsonataExpressions are the lengths of the expressions.
var jsonataExpressions = []struct {
	name string
	size int
}{
	{"32B", 0}, {"1KiB", 1 << 10}, {"16KiB", 16 << 10},
}

// jsonataExpression is an array of sums over the input, one or as many as fit
// in size bytes.
func jsonataExpression(size int) string {
	const sum = `$states.input.items[1] + 1`

	return `[` + sum + strings.Repeat(`,`+sum, size/len(`,`+sum)) + `]`
}

func jsonataMachine(states string) string {
	return `{"QueryLanguage":"JSONata","StartAt":"A","States":{` + states + `}}`
}

// jsonataBudget is the most bytes of expression and input one iteration of a
// cell reads, the cells over it being left out: at 16 callers, those of the
// 16 KiB input and of the 16 KiB expression. In a container of 4 CPUs the
// input's took 6.7 to 10.0 ms, the slowest of three runs; the slowest cells
// kept are BenchmarkJSONataParse of 16 KiB at 5.0 ms and the Task of 1 KiB at
// 16 callers at 2.1 ms.
const jsonataBudget = 64 << 10

// BenchmarkJSONataState runs a machine of one or two states on each call,
// across the state, expression, input and concurrency axes.
func BenchmarkJSONataState(b *testing.B) {
	for _, s := range jsonataStates {
		for _, e := range jsonataExpressions {
			definition := fmt.Sprintf(s.definition, jsonataExpression(e.size))

			for _, in := range syncInputs {
				for _, callers := range []int{1, 16} {
					if (e.size+len(in.input))*callers > jsonataBudget {
						continue
					}

					name := fmt.Sprintf("state=%s/expression=%s/input=%s/concurrency=%d", s.name, e.name, in.name, callers)

					b.Run(name, func(b *testing.B) { benchJSONata(b, definition, in.input, callers) })
				}
			}
		}
	}
}

// BenchmarkJSONataMap runs a Map state whose Items, ItemSelector and iterations
// evaluate an expression each, across the mode of its processor and the number
// of its items.
func BenchmarkJSONataMap(b *testing.B) {
	modes := []struct{ name, config string }{
		{"inline", `{"Mode":"INLINE"}`},
		{"distributed", `{"Mode":"DISTRIBUTED","ExecutionType":"EXPRESS"}`},
	}

	for _, mode := range modes {
		definition := jsonataMachine(`"A":{"Type":"Map","Items":"{% $states.input.items %}",` +
			`"ItemSelector":{"v":"{% $states.context.Map.Item.Value %}"},` +
			`"ItemProcessor":{"ProcessorConfig":` + mode.config + `,"StartAt":"I","States":{` +
			`"I":{"Type":"Pass","Output":"{% $states.input.v * 2 %}","End":true}}},"End":true}`)

		for _, width := range []int{1, 10, 100} {
			input := `{"items":[0` + strings.Repeat(`,7`, width-1) + `]}`

			b.Run("mode="+mode.name+"/width="+strconv.Itoa(width), func(b *testing.B) {
				benchJSONata(b, definition, input, 1)
			})
		}
	}
}

func benchJSONata(b *testing.B, definition, input string, callers int) {
	h := tasksHandler(b, stepfunctions.New(nil), map[string]fakeFunction{fnARN: echo})
	require.NoError(b, send(h, newSink(), opCreate,
		marshal(b, obj{kName: "jsonata", kDefinition: definition, kRoleArn: role, kType: express})))

	req := obj{kStateMachineArn: arnPrefix + "jsonata", kInput: input}

	// A run that fails is answered 200 too: the cell must measure one that
	// succeeds.
	out := serveOnce(b, h, targetSFN, "states", opStartSync, req)
	require.Equal(b, statusOK, out[kStatus], "%v", out)

	body := marshal(b, req)
	sinks := make([]*sink, callers)

	for caller := range callers {
		sinks[caller] = newSink()
	}

	b.SetBytes(int64(len(input) * callers))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(callers, func(caller int) error {
			return send(h, sinks[caller], opStartSync, body)
		})
		require.NoError(b, err)
	}
}

// BenchmarkJSONataParse reads a definition and compiles its expression, which
// a machine pays once, across the expression axis.
func BenchmarkJSONataParse(b *testing.B) {
	for _, e := range jsonataExpressions {
		definition := jsonataMachine(`"A":{"Type":"Pass","Output":"{% ` + jsonataExpression(e.size) + ` %}","End":true}`)

		b.Run("expression="+e.name, func(b *testing.B) {
			b.SetBytes(int64(len(definition)))
			b.ReportAllocs()

			for b.Loop() {
				_, err := asl.ParseProgram(definition)
				require.NoError(b, err)
			}
		})
	}
}
