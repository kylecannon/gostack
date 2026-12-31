package stepfunctions_test

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

const (
	// redriveBranches and redriveItems are how many parts the last of which
	// fails.
	redriveBranches = 10
	redriveItems    = 100
	// redrivesPerRun is how many redrives an execution gets before the State is
	// emptied and another takes its place, untimed: a history has room for
	// 25,000 events, and one redrive adds up to 5. A map run is redriven 1,000
	// times at most.
	redrivesPerRun = 1000
)

// redriveMachines are the machine shapes of BenchmarkRedriveExecution. Each
// fails again after a redrive.
var redriveMachines = []struct {
	name, definition string
}{
	{"task", taskMachine(`"` + fnARN + `"`)},
	{"parallel", `{"StartAt":"P","States":{"P":{"Type":"Parallel","End":true,"Branches":[` +
		strings.Repeat(`{"StartAt":"A","States":{"A":{"Type":"Pass","End":true}}},`, redriveBranches-1) +
		`{"StartAt":"F","States":{"F":{"Type":"Fail"}}}]}}}`},
	{"map100", `{"StartAt":"M","States":{"M":{"Type":"Map","ItemsPath":"$.items","MaxConcurrency":1,"End":true,` +
		`"ItemProcessor":{"StartAt":"C","States":{"C":{"Type":"Choice","Default":"A","Choices":[` +
		`{"Variable":"$","NumericEquals":` + strconv.Itoa(redriveItems) + `,"Next":"F"}]},` +
		`"A":{"Type":"Pass","End":true},"F":{"Type":"Fail"}}}}}}`},
	{"distributed100", `{"StartAt":"M","States":{"M":{"Type":"Map","ItemsPath":"$.items","MaxConcurrency":1,"End":true,` +
		`"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"C",` +
		`"States":{"C":{"Type":"Choice","Default":"A","Choices":[` +
		`{"Variable":"$","NumericEquals":` + strconv.Itoa(redriveItems) + `,"Next":"F"}]},` +
		`"A":{"Type":"Pass","End":true},"F":{"Type":"Fail"}}}}}}`},
}

// BenchmarkRedriveExecution redrives an execution that failed, through the real
// gateway handler (docs/standards.md, "Benchmarks"), and waits until it has
// failed again. The machine axis is what a redrive has to put back: a Task whose
// Lambda function fails, a Parallel state of 10 branches of which 9 succeeded
// with their input as output, a Map of 100 items of which 99 succeeded, and a
// distributed Map of the same items, whose map run goes on. The input axis is the
// size of the execution input. For example
//
//	BenchmarkRedriveExecution/machine=map100/input=16KiB
func BenchmarkRedriveExecution(b *testing.B) {
	for _, m := range redriveMachines {
		for _, in := range syncInputs {
			b.Run(fmt.Sprintf("machine=%s/input=%s", m.name, in.name), func(b *testing.B) {
				benchRedrive(b, m.definition, `{"items":`+numbers(redriveItems)+`,"in":`+in.input+`}`)
			})
		}
	}
}

func benchRedrive(b *testing.B, definition, input string) {
	p := stepfunctions.New(nil)
	b.Cleanup(func() { p.Close(b.Context()) })

	h := tasksHandler(b, p, map[string]fakeFunction{fnARN: func([]byte) (int, string, string) {
		return http.StatusOK, "Unhandled", `{"errorType":"E","errorMessage":"m"}`
	}})

	exec := execPrefix + "m:e"
	w := newSink()
	body := marshal(b, obj{kExecutionArn: exec})

	// failed makes the State hold one execution, which has failed.
	failed := func() {
		p.Reset("", "")
		require.NoError(b, send(h, w, opCreate, marshal(b, obj{kName: "m", kDefinition: definition, kRoleArn: role})))
		require.NoError(b, send(h, w, opStart,
			marshal(b, obj{kStateMachineArn: arnPrefix + "m", kName: "e", kInput: input})))
		stepfunctions.AwaitExecution(p, benchAccount, benchRegion, exec)
	}

	failed()
	b.SetBytes(int64(len(input)))
	b.ReportAllocs()

	for i := 1; b.Loop(); i++ {
		if i%redrivesPerRun == 0 {
			b.StopTimer()
			failed()
			b.StartTimer()
		}

		// One that succeeded would refuse the next redrive.
		require.NoError(b, send(h, w, opRedrive, body))
		stepfunctions.AwaitExecution(p, benchAccount, benchRegion, exec)
	}
}
