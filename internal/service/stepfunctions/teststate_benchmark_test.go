package stepfunctions_test

import (
	"fmt"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// The TestState matrix (docs/standards.md, "Benchmarks"): one TestState call
// through the real gateway handler, across the state under test, the
// inspection level and the input size. Sub-benchmark names carry the axes,
// for example
//
//	BenchmarkTestState/state=task-mocked/level=TRACE/input=16KiB/concurrency=16
//
// The Task states are mocked or call a function that answers its payload; at
// concurrency 16 one iteration is 16 simultaneous calls, so ns/op is per
// sixteen.
var testStates = []struct {
	name, definition string
	mock             obj
	roleArn          string
}{
	{name: "pass", definition: `{"Type":"Pass","End":true}`},
	{
		name: "choice",
		definition: `{"Type":"Choice","Choices":[{"Variable":"$.items","IsPresent":true,"Next":"A"}],` +
			`"Default":"B"}`,
	},
	{
		name: "task-mocked", roleArn: role,
		definition: `{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke",` +
			`"Parameters":{"FunctionName":"f"},"End":true}`,
		mock: obj{kResult: `{"Payload":{}}`},
	},
	{name: "task-lambda", roleArn: role, definition: `{"Type":"Task","Resource":"` + fnARN + `","End":true}`},
}

// BenchmarkTestState calls TestState across the state, level, input and
// concurrency axes.
func BenchmarkTestState(b *testing.B) {
	for _, s := range testStates {
		for _, level := range []string{levelInfo, levelTrace} {
			for _, in := range syncInputs {
				for _, callers := range []int{1, 16} {
					name := fmt.Sprintf("state=%s/level=%s/input=%s/concurrency=%d", s.name, level, in.name, callers)

					b.Run(name, func(b *testing.B) {
						benchTestState(b, s.definition, s.mock, s.roleArn, level, in.input, callers)
					})
				}
			}
		}
	}
}

func benchTestState(b *testing.B, definition string, mock obj, roleArn string, level, input string, callers int) {
	p := stepfunctions.New(nil)
	h := tasksHandler(b, p, map[string]fakeFunction{fnARN: echo})

	req := obj{kDefinitn: definition, kInput: input, kInspLevel: level}
	if mock != nil {
		req[kMock] = mock
	}

	if roleArn != "" {
		req["roleArn"] = roleArn
	}

	body := marshal(b, req)

	out := serveOnce(b, h, targetSFN, "states", opTestState, req)
	require.Equal(b, statusOK, out[kStatus], "%v", out)

	sinks := make([]*sink, callers)
	for caller := range callers {
		sinks[caller] = newSink()
	}

	b.SetBytes(int64(len(input) * callers))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(callers, func(caller int) error {
			return send(h, sinks[caller], opTestState, body)
		})
		require.NoError(b, err)
	}
}
