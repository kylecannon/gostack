package stepfunctions_test

import (
	"fmt"
	"maps"
	"strconv"
	"strings"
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
// The state axis is what the call tests: a Pass, a Choice, a Task that is
// mocked, calls a function, ends RETRIABLE or CAUGHT_ERROR on a mocked error,
// is mocked with a result of 40 entries checked against its API shape in each
// field validation mode, takes a context object and variables, a state named
// inside a machine's Parallel branch, a mocked Map that records its inspection
// data and a mocked Parallel, and in JSONata a Pass with no expressions, a
// mocked Task and a mocked Map, whose expressions each call compiles. At
// concurrency 16 one iteration is 16 simultaneous calls, so ns/op is per
// sixteen. The slowest cell measured 4.2 ms on 10 cores.
type testStateCell struct {
	name string
	// request is the TestState call, without its input and level.
	request obj
	// status is the status the call answers with.
	status string
	// compiles is set when the state has expressions. 16 calls with the
	// 16 KiB input took 9.1 to 13.0 ms in a container of 4 CPUs, over the 8 a
	// cell may take, and are left out.
	compiles bool
}

const (
	mockedInvoke = `{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke",` +
		`"Parameters":{"FunctionName":"f","Payload.$":"$$"},"End":true}`
	mapState = `{"Type":"Map","ItemsPath":"$.items","ToleratedFailureCount":2,` +
		`"ItemProcessor":{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}},"End":true}`
	parallelState = `{"Type":"Parallel","Branches":[{"StartAt":"A","States":{"A":{"Type":"Pass","End":true}}},` +
		`{"StartAt":"B","States":{"B":{"Type":"Pass","End":true}}}],"End":true}`
	nestedMachine = `{"StartAt":"P","States":{"P":{"Type":"Parallel","End":true,"Branches":[` +
		`{"StartAt":"Inner","States":{"Inner":{"Type":"Pass","End":true}}}]}}}`
	retryTask = `{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Parameters":{"FunctionName":"f"},` +
		`"Retry":[{"ErrorEquals":["Boom"],"IntervalSeconds":2,"MaxAttempts":5}],"End":true}`
	catchTask = `{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Parameters":{"FunctionName":"f"},` +
		`"Catch":[{"ErrorEquals":["Boom"],"Next":"H"}],"End":true}`
	listObjects = `{"Type":"Task","Resource":"arn:aws:states:::aws-sdk:s3:listObjectsV2",` +
		`"Parameters":{"Bucket":"b"},"End":true}`
)

// listing is a mocked ListObjectsV2 answer of 40 objects.
func listing() string {
	var b strings.Builder

	b.WriteString(`{"Contents":[`)

	for i := range 40 {
		if i > 0 {
			b.WriteByte(',')
		}

		b.WriteString(`{"Key":"object-` + strconv.Itoa(i) + `","Size":` + strconv.Itoa(i) + `,"StorageClass":"STANDARD"}`)
	}

	b.WriteString(`],"IsTruncated":false}`)

	return b.String()
}

func testStateCells() []testStateCell {
	boomMock := obj{kErrorOutput: obj{kError: boom, kCause: "c"}}
	validated := func(mode string) obj {
		return obj{
			kDefinitn: listObjects, kMock: obj{kResult: listing(), "fieldValidationMode": mode},
			kRoleArn: role,
		}
	}

	return []testStateCell{
		{name: "pass", request: obj{kDefinitn: passEnd}, status: statusOK},
		{name: "choice", status: statusOK, request: obj{kDefinitn: `{"Type":"Choice","Choices":[` +
			`{"Variable":"$.items","IsPresent":true,"Next":"A"}],"Default":"B"}`}},
		{name: "task-mocked", status: statusOK, request: obj{
			kDefinitn: mockedInvoke, kMock: obj{kResult: payloadX}, kRoleArn: role,
		}},
		{name: "task-lambda", status: statusOK, request: obj{
			kDefinitn: `{"Type":"Task","Resource":"` + fnARN + `","End":true}`, kRoleArn: role,
		}},
		{name: "task-retriable", status: "RETRIABLE", request: obj{
			kDefinitn: retryTask, kMock: boomMock, kStateConfig: obj{kRetryCount: 2},
		}},
		{name: "task-caught", status: "CAUGHT_ERROR", request: obj{kDefinitn: catchTask, kMock: boomMock}},
		{name: "validation=STRICT", status: statusOK, request: validated("STRICT")},
		{name: "validation=PRESENT", status: statusOK, request: validated("PRESENT")},
		{name: "validation=NONE", status: statusOK, request: validated("NONE")},
		{name: "task-context-variables", status: statusOK, request: obj{
			kDefinitn: mockedInvoke, kMock: obj{kResult: payloadX}, kVariables: `{"a":1,"b":[1,2]}`,
			kContext: `{"Execution":{"Id":"i","Name":"n"},"State":{"Name":"s","RetryCount":0}}`,
		}},
		{name: "nested-state", status: statusOK, request: obj{kDefinitn: nestedMachine, kStateName: "Inner"}},
		{name: "map-mocked", status: statusOK, request: obj{kDefinitn: mapState, kMock: obj{kResult: `[1,2,3]`}}},
		{name: "parallel-mocked", status: statusOK, request: obj{
			kDefinitn: parallelState, kMock: obj{kResult: `[1,2]`},
		}},
		{name: "jsonata-pass", status: statusOK, request: obj{
			kDefinitn: `{"QueryLanguage":"JSONata","Type":"Pass","Output":{"a":1},"End":true}`,
		}},
		{name: "jsonata-task-mocked", status: statusOK, compiles: true, request: obj{
			kDefinitn: `{"QueryLanguage":"JSONata","Type":"Task","Resource":"arn:aws:states:::lambda:invoke",` +
				`"Arguments":{"FunctionName":"f","Payload":"{% $states.input %}"},` +
				`"Output":"{% $states.result.Payload %}","End":true}`,
			kMock: obj{kResult: payloadX}, kRoleArn: role,
		}},
		{name: "jsonata-map-mocked", status: statusOK, compiles: true, request: obj{
			kDefinitn: `{"QueryLanguage":"JSONata","Type":"Map","Items":"{% $states.input.items %}",` +
				`"ToleratedFailureCount":"{% $count($states.input.items) %}",` +
				`"ItemProcessor":{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}},"End":true}`,
			kMock: obj{kResult: `[1,2,3]`},
		}},
	}
}

// BenchmarkTestState calls TestState across the state, level, input and
// concurrency axes.
func BenchmarkTestState(b *testing.B) {
	for _, s := range testStateCells() {
		for _, level := range []string{levelInfo, levelTrace} {
			for _, in := range syncInputs {
				for _, callers := range []int{1, 16} {
					if s.compiles && callers > 1 && len(in.input) > 16<<10 {
						continue
					}

					name := fmt.Sprintf("state=%s/level=%s/input=%s/concurrency=%d", s.name, level, in.name, callers)

					b.Run(name, func(b *testing.B) { benchTestState(b, s, level, in.input, callers) })
				}
			}
		}
	}
}

func benchTestState(b *testing.B, cell testStateCell, level, input string, callers int) {
	p := stepfunctions.New(nil)
	h := tasksHandler(b, p, map[string]fakeFunction{fnARN: echo})

	req := obj{kInput: input, kInspLevel: level}
	maps.Copy(req, cell.request)

	body := marshal(b, req)

	// A call that is refused answers 400: the cell must measure one that
	// answers what it names.
	out := serveOnce(b, h, targetSFN, "states", opTestState, req)
	require.Equal(b, cell.status, out[kStatus], "%v", out)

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
