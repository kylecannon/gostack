package asl

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// distributedMap is a distributed Map state named M with the given fields,
// whose items run processor.
func distributedMap(fields, processor string) string {
	return `{"StartAt":"M","States":{"M":{"Type":"Map",` + fields + `"ItemProcessor":{"ProcessorConfig":
		{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},"StartAt":"P","States":{` + processor + `}},"End":true}}}`
}

const passItem = `"P":{"Type":"Pass","End":true}`

// The events every case opens with, the item list most use and a reader
// whose MaxItems comes from the input, and a list of one item.
const (
	evStarted   = "1 0 ExecutionStarted"
	evEntered   = "2 0 MapStateEntered"
	evMapStart  = "3 2 MapStateStarted"
	evRun       = "4 3 MapRunStarted"
	evRunFailed = "5 4 MapRunFailed"
	oneTwoThree = `[1,2,3]`
	maxPath     = `{"InputType":"JSON","MaxItemsPath":"$.Max"}`
	one         = `[1]`
)

// failOnTwo fails the item 2 and passes every other.
const failOnTwo = `"P":{"Type":"Choice","Choices":[{"Variable":"$","NumericEquals":2,"Next":"F"}],"Default":"S"},
	"F":{"Type":"Fail","Error":"E"},"S":{"Type":"Pass","End":true}`

// s3Files answers getObject with the body of each key and records every call.
type s3Files struct {
	bodies map[string]string
	calls  []string
}

func (s *s3Files) call(action string, parameters any) (any, error) {
	p, _ := parameters.(*Object)
	key, _ := p.Get("Key")
	k, _ := key.(string)
	s.calls = append(s.calls, action+" "+k)

	if action == "putObject" {
		return NewObject(), nil
	}

	return s.bodies[k], nil
}

func runWith(t *testing.T, definition, input string, s3 func(string, any) (any, error)) *Execution {
	t.Helper()

	x := startOn(t, definition, input, fakeHost{s3: s3})

	select {
	case <-x.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the execution did not end")
	}

	return x
}

// chain is each event as "id prev type".
func chain(x *Execution) []string {
	history := x.History()
	out := make([]string, 0, len(history))

	for _, ev := range history {
		out = append(out, itoa(*ev.Id)+" "+itoa(*ev.PreviousEventId)+" "+*ev.Type)
	}

	return out
}

func Test_distributedMap(t *testing.T) {
	ran := []string{
		evStarted, evEntered, evMapStart, evRun,
		"5 4 MapRunSucceeded", "6 5 MapStateSucceeded", "7 5 MapStateExited", "8 7 ExecutionSucceeded",
	}
	exceeded := []string{evStarted, evEntered, evMapStart, evRun, evRunFailed, "6 5 MapStateFailed", "7 6 ExecutionFailed"}

	cases := []struct {
		name       string
		definition string
		input      string
		status     string
		output     string
		events     []string
		counts     MapRunCounts
	}{
		{
			name: "items", definition: distributedMap(`"MaxConcurrency":1,`, passItem), input: oneTwoThree,
			status: StatusSucceeded, output: oneTwoThree, events: ran,
			counts: MapRunCounts{Succeeded: 3, ResultsWritten: 3, Total: 3},
		},
		{
			name: "no items", definition: distributedMap(``, passItem), input: `[]`,
			status: StatusSucceeded, output: `[]`, events: ran,
		},
		{
			name: "a tolerated failed item is null", definition: distributedMap(`"ToleratedFailureCount":1,`, failOnTwo),
			input: oneTwoThree, status: StatusSucceeded, output: `[1,null,3]`, events: ran,
			counts: MapRunCounts{Failed: 1, Succeeded: 2, ResultsWritten: 2, Total: 3},
		},
		{
			name:       "a failure tolerated by percentage",
			definition: distributedMap(`"ToleratedFailurePercentage":34,`, failOnTwo),
			input:      oneTwoThree, status: StatusSucceeded, output: `[1,null,3]`, events: ran,
			counts: MapRunCounts{Failed: 1, Succeeded: 2, ResultsWritten: 2, Total: 3},
		},
		{
			name: "no tolerance fails on the first failed item", definition: distributedMap(`"MaxConcurrency":1,`, failOnTwo),
			input: oneTwoThree, status: StatusFailed, events: exceeded,
		},
		{
			name:       "a failure over the percentage",
			definition: distributedMap(`"MaxConcurrency":1,"ToleratedFailurePercentage":33,`, failOnTwo),
			input:      oneTwoThree, status: StatusFailed, events: exceeded,
		},
		{
			// The ItemSelector fails on every item: the first failure ends
			// the run, which a loop that stopped at it left RUNNING.
			name:       "an item selector failure",
			definition: distributedMap(`"MaxConcurrency":1,"ItemSelector":{"v.$":"$.missing"},`, passItem),
			input:      oneTwo, status: StatusFailed, events: exceeded,
		},
		{
			name: "a tolerated item selector failure goes on to the next item",
			definition: distributedMap(`"MaxConcurrency":1,"ToleratedFailureCount":5,"ItemSelector":{"v.$":"$.missing"},`,
				passItem),
			input: `[1,2]`, status: StatusSucceeded, output: `[null,null]`, events: ran,
			counts: MapRunCounts{Failed: 2, Total: 2},
		},
		{
			name: "a MaxConcurrency past the item count", definition: distributedMap(`"MaxConcurrency":4000000000000000000,`,
				passItem),
			input: oneTwoThree, status: StatusSucceeded, output: oneTwoThree, events: ran,
			counts: MapRunCounts{Succeeded: 3, ResultsWritten: 3, Total: 3},
		},
		{
			name: "item selector",
			definition: distributedMap(`"ItemSelector":{"v.$":"$$.Map.Item.Value","i.$":"$$.Map.Item.Index"},`,
				passItem),
			input:  `["a","b"]`,
			status: StatusSucceeded, output: `[{"v":"a","i":0},{"v":"b","i":1}]`, events: ran,
			counts: MapRunCounts{Succeeded: 2, ResultsWritten: 2, Total: 2},
		},
		{
			name:       "tolerated count path not an integer",
			definition: distributedMap(`"ToleratedFailureCountPath":"$.n","ItemsPath":"$.items",`, passItem),
			input:      `{"n":"NoNumber","items":[]}`, status: StatusFailed,
			events: []string{evStarted, evEntered, evMapStart, "4 3 ExecutionFailed"},
		},
		{
			name:       "tolerated percentage path out of range",
			definition: distributedMap(`"ToleratedFailurePercentagePath":"$.n","ItemsPath":"$.items",`, passItem),
			input:      `{"n":100.1,"items":[]}`, status: StatusFailed,
			events: []string{evStarted, evEntered, evMapStart, "4 3 ExecutionFailed"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			x := runWith(t, c.definition, c.input, nil)

			r := x.Result()
			require.Equal(t, c.status, r.Status)
			require.Equal(t, c.events, chain(x))

			if c.status != StatusSucceeded {
				if slices.Equal(c.events, exceeded) {
					require.Equal(t, statesExceedTolerance, *r.Error)
					require.Equal(t, exceedToleranceCause, *r.Cause)
					require.Equal(t, MapRunFailed, x.MapRuns()[0].Status)
				}

				return
			}

			require.Equal(t, c.output, Compact(r.Output))

			runs := x.MapRuns()
			require.Len(t, runs, 1)
			require.Equal(t, MapRunSucceeded, runs[0].Status)
			require.Equal(t, c.counts, runs[0].Items)
			require.Equal(t, c.counts, runs[0].Executions)
			require.True(t, strings.HasPrefix(runs[0].ARN, "arn:aws:states:us-east-1:000000000000:mapRun:m/"))
			require.Equal(t, *x.History()[3].MapRunStartedEventDetails.MapRunArn, runs[0].ARN)
		})
	}
}

func Test_toleranceCauses(t *testing.T) {
	cases := []struct {
		field, value, cause string
	}{
		{
			"ToleratedFailureCountPath", `{}`,
			`The ToleratedFailureCountPath field refers to value "{}" which is not a valid integer: $.n`,
		},
		{"ToleratedFailureCountPath", `-1`, `ToleratedFailureCount cannot be negative.`},
		{
			"ToleratedFailurePercentagePath", `"NoNumber"`,
			`The ToleratedFailurePercentagePath field refers to value "NoNumber" which is not a valid float: $.n`,
		},
		{"ToleratedFailurePercentagePath", `-1.1`, `ToleratedFailurePercentage must be between 0 and 100.`},
	}

	for _, c := range cases {
		t.Run(c.field+"="+c.value, func(t *testing.T) {
			x := runWith(t, distributedMap(`"`+c.field+`":"$.n","ItemsPath":"$.items",`, passItem),
				`{"n":`+c.value+`,"items":[]}`, nil)

			r := x.Result()
			require.Equal(t, statesRuntime, *r.Error)
			require.Equal(t, "An error occurred while executing the state 'M' (entered at the event id #2). "+c.cause,
				*r.Cause)
		})
	}

	x := runWith(t, distributedMap(`"ToleratedFailureCountPath":"$.n","ToleratedFailurePercentagePath":"$.p",
		"ItemsPath":"$.items",`, passItem), `{"n":"2","p":5,"items":[]}`, nil)
	require.Equal(t, StatusSucceeded, x.Result().Status)
	require.Equal(t, int64(2), x.MapRuns()[0].ToleratedFailureCount)
	require.InDelta(t, 5.0, x.MapRuns()[0].ToleratedFailurePercentage, 0)
}

// readerMap is a distributed Map whose ItemReader reads the key file with
// the given ReaderConfig.
func readerMap(config string) string {
	return distributedMap(`"ItemReader":{"Resource":"arn:aws:states:::s3:getObject",
		"Parameters":{"Bucket":"b","Key.$":"$.Key"},"ReaderConfig":`+config+`},`, passItem)
}

func Test_itemReader(t *testing.T) {
	const csvFile = "Col2,Col1,Name\nb1,a1,n1\nb2,a2\n\nb4,a4,n4,extra\n"

	failed := []string{
		evStarted, evEntered, evMapStart, evRun,
		evRunFailed, "6 5 MapStateFailed", "7 6 ExecutionFailed",
	}

	cases := []struct {
		name   string
		config string
		body   string
		input  string
		output string
		events []string
		cause  string
	}{
		{
			name: "json", config: `{"InputType":"JSON"}`, body: `[{"a":1},2,"x"]`, output: `[{"a":1},2,"x"]`,
		},
		{
			name: "json max items", config: `{"InputType":"JSON","MaxItems":2}`, body: oneTwoThree, output: `[1,2]`,
		},
		{
			name: "json max items path from a string", config: maxPath,
			body: oneTwoThree, input: `"Max":"1",`, output: one,
		},
		{
			name: "json not a list", config: `{"InputType":"JSON"}`, body: `{"a":1}`, events: failed,
			cause: "Attempting to map over non-iterable node.",
		},
		{
			name: "negative max items path", config: maxPath, body: one,
			input: `"Max":-1,`, events: failed, cause: "field MaxItems must be positive",
		},
		{
			name: "max items path not an integer", config: maxPath, body: one,
			input: `"Max":"x",`, cause: "The MaxItemsPath field refers to value 'x' which is not a valid integer: $.Max",
			events: []string{
				evStarted, evEntered, evMapStart, evRun,
				evRunFailed, "6 5 ExecutionFailed",
			},
		},
		{
			name: "csv first row", config: `{"InputType":"CSV","CSVHeaderLocation":"FIRST_ROW"}`, body: csvFile,
			output: `[{"Col1":"a1","Col2":"b1","Name":"n1"},{"Col1":"a2","Col2":"b2","Name":""},` +
				`{"Col1":"","Col2":"","Name":""},{"Col1":"a4","Col2":"b4","Name":"n4"}]`,
		},
		{
			name: "csv given headers and max items", body: "x,y\n1,2\n",
			config: `{"InputType":"CSV","CSVHeaderLocation":"GIVEN","CSVHeaders":["B","A1"],"MaxItems":1}`,
			output: `[{"A1":"y","B":"x"}]`,
		},
		{
			name: "csv duplicate headers", config: `{"InputType":"CSV","CSVHeaderLocation":"GIVEN","CSVHeaders":["A","A"]}`,
			body: "1,2\n", events: failed, cause: "CSV headers cannot contain duplicates.",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			files := &s3Files{bodies: map[string]string{"f": c.body}}
			x := runWith(t, readerMap(c.config), `{`+c.input+`"Key":"f"}`, files.call)
			r := x.Result()

			if c.cause != "" {
				require.Equal(t, StatusFailed, r.Status)
				require.Equal(t, statesItemReaderFailed, *r.Error)
				require.Equal(t, c.cause, *r.Cause)
				require.Equal(t, c.events, chain(x))
				require.Equal(t, MapRunFailed, x.MapRuns()[0].Status)

				d := x.History()[4].MapRunFailedEventDetails
				require.Equal(t, c.cause, *d.Cause)

				return
			}

			require.Equal(t, []string{"getObject f"}, files.calls)
			require.Equal(t, StatusSucceeded, r.Status, "%v", r.Cause)
			require.Equal(t, c.output, Compact(r.Output))
		})
	}
}

func Test_resultWriter(t *testing.T) {
	files := &s3Files{}
	x := runWith(t, distributedMap(`"Label":"L","ResultWriter":{"Resource":"arn:aws:states:::s3:putObject",
		"Parameters":{"Bucket":"out","Prefix":"jobs"}},`, passItem), one, files.call)

	r := x.Result()
	require.Equal(t, StatusSucceeded, r.Status)

	arn := x.MapRuns()[0].ARN
	require.True(t, strings.HasPrefix(arn, "arn:aws:states:us-east-1:000000000000:mapRun:m/L:"))
	require.Equal(t, "arn:aws:states:us-east-1:000000000000:stateMachine:m/L", x.MapRuns()[0].MachineARN)

	key := "jobs/" + arn[strings.LastIndexByte(arn, ':')+1:] + "/manifest.json"
	require.Equal(t, []string{"putObject " + key}, files.calls)
	require.Equal(t, `{"MapRunArn":"`+arn+`","ResultWriterDetails":{"Bucket":"out","Key":"`+key+`"}}`, Compact(r.Output))
}

func Test_csvRows(t *testing.T) {
	cases := []struct {
		text string
		rows [][]string
	}{
		{"", nil},
		{"a,b\n", [][]string{{"a", "b"}}},
		{"a,b", [][]string{{"a", "b"}}},
		{"a,\n", [][]string{{"a", ""}}},
		{"\n\na\n", [][]string{{}, {}, {"a"}}},
		{"a\r\nb\rc", [][]string{{"a"}, {"b"}, {"c"}}},
		{`"a,b","c""d"` + "\n", [][]string{{"a,b", `c"d`}}},
		{"\"multi\nline\",x", [][]string{{"multi\nline", "x"}}},
		{`"a"b,c`, [][]string{{"ab", "c"}}},
		{`a"b,c`, [][]string{{`a"b`, "c"}}},
		{`"open`, [][]string{{"open"}}},
	}

	for _, c := range cases {
		require.Equal(t, c.rows, csvRows(c.text), "%q", c.text)
	}
}

// FuzzCSVRows checks that csvRows never panics and that a text with no
// quotes or carriage returns splits on newlines and commas.
func FuzzCSVRows(f *testing.F) {
	for _, seed := range []string{"", "a,b\nc", "\"x\"\"y\",z\r\n", "\n\n", "a,\"b\nc\"", "\"", ","} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, text string) {
		rows := csvRows(text)

		if strings.ContainsAny(text, "\"\r") {
			return
		}

		lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
		if text == "" {
			lines = nil
		}

		require.Len(t, rows, len(lines))

		for i, line := range lines {
			if line == "" {
				require.Empty(t, rows[i])

				continue
			}

			require.Equal(t, strings.Split(line, ","), rows[i])
		}
	})
}
