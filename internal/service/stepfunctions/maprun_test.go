package stepfunctions_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/blob"
	"github.com/kylecannon/gostack/internal/service/s3"
	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// csvReader is a distributed Map that reads a CSV file from S3, with a header
// row, and writes its manifest under the prefix jobs.
const csvReader = `{"StartAt":"M","States":{"M":{"Type":"Map","MaxConcurrency":1,"Label":"Rows",
	"ItemReader":{"Resource":"arn:aws:states:::s3:getObject","Parameters":{"Bucket.$":"$.Bucket","Key.$":"$.Key"},
		"ReaderConfig":{"InputType":"CSV","CSVHeaderLocation":"FIRST_ROW"}},
	"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},
		"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}},
	"ResultSelector":{"rows.$":"$"},"ResultPath":"$.out","End":true}}}`

// listReader is a distributed Map over the objects a ListObjectsV2 call finds.
const listReader = `{"StartAt":"M","States":{"M":{"Type":"Map",
	"ItemReader":{"Resource":"arn:aws:states:::s3:listObjectsV2","Parameters":{"Bucket.$":"$.Bucket"}},
	"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},
		"StartAt":"P","States":{"P":{"Type":"Pass","Parameters":{"k.$":"$.Key","n.$":"$.Size"},"End":true}}},
	"End":true}}}`

const writer = `{"StartAt":"M","States":{"M":{"Type":"Map",
	"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},
		"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}},
	"ResultWriter":{"Resource":"arn:aws:states:::s3:putObject","Parameters":{"Bucket":"data","Prefix":"jobs"}},
	"End":true}}}`

// withS3 serves Step Functions with an S3 of its own, which a Map state's
// ItemReader and ResultWriter call through internal/inproc.
func withS3(t *testing.T) *local {
	t.Helper()

	store := s3.New(func() s3.Settings { return s3.Settings{LocalstackHost: "localhost.localstack.cloud:4566"} },
		blob.NewEphemeral(t.TempDir()))
	t.Cleanup(func() { store.Close(context.WithoutCancel(t.Context())) })

	return &local{t: t, h: handlerFor(t, stepfunctions.New(nil), nil, store.Registration())}
}

// s3 sends an S3 request that must succeed and returns its body.
func (l *local) s3(method, path, body string) string {
	l.t.Helper()

	req := httptest.NewRequestWithContext(l.t.Context(), method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/s3"+
		"/aws4_request, SignedHeaders=host, Signature=x")

	rec := httptest.NewRecorder()
	l.h.ServeHTTP(rec, req)
	require.Equal(l.t, http.StatusOK, rec.Code, "%s %s: %s", method, path, rec.Body.String())

	out, err := io.ReadAll(rec.Body)
	require.NoError(l.t, err)

	return string(out)
}

func TestDistributedMapReadsS3(t *testing.T) {
	l := withS3(t)
	l.s3(http.MethodPut, "/data", "")
	l.s3(http.MethodPut, "/data/rows.csv", "Col1,Col2\nv1,v2\nv3,v4\n")

	exec := l.start(l.machine("csv", csvReader, nil), `{"Bucket":"data","Key":"rows.csv"}`, nil)
	out := l.awaitEndReal(exec)
	require.Equal(t, statusDone, out[kStatus], "%v", out)
	require.JSONEq(t, `{"Bucket":"data","Key":"rows.csv",`+
		`"out":{"rows":[{"Col1":"v1","Col2":"v2"},{"Col1":"v3","Col2":"v4"}]}}`, str(t, out[kOutput]))

	runs := list(t, l.ok("ListMapRuns", obj{kExecutionArn: exec}), "mapRuns")
	require.Len(t, runs, 1)

	mapRun := str(t, runs[0]["mapRunArn"])
	require.Contains(t, mapRun, ":mapRun:csv/Rows:")
	require.True(t, strings.HasSuffix(str(t, runs[0]["stateMachineArn"]), ":stateMachine:csv/Rows"))
	require.Contains(t, runs[0], "stopDate")

	d := l.ok("DescribeMapRun", obj{"mapRunArn": mapRun})
	require.Equal(t, "SUCCEEDED", d[kStatus])
	require.Equal(t, exec, d[kExecutionArn])
	require.InDelta(t, 1, d["maxConcurrency"], 0)

	counts := map[string]any{
		"aborted": 0.0, "failed": 0.0, "pending": 0.0, "resultsWritten": 2.0, "running": 0.0, "succeeded": 2.0,
		"timedOut": 0.0, "total": 2.0,
	}
	require.Equal(t, counts, d["itemCounts"])
	require.Equal(t, counts, d["executionCounts"])

	l.fail("DescribeMapRun", obj{"mapRunArn": mapRun + "x"}, "ResourceNotFound", "")

	l.s3(http.MethodPut, "/data/b.txt", "12")

	exec = l.start(l.machine("list", listReader, nil), `{"Bucket":"data"}`, nil)
	out = l.awaitEndReal(exec)
	require.Equal(t, statusDone, out[kStatus], "%v", out)
	require.JSONEq(t, `[{"k":"b.txt","n":2},{"k":"rows.csv","n":22}]`, str(t, out[kOutput]))

	exec = l.start(l.machine("writer", writer, nil), `[1,2]`, nil)
	out = l.awaitEndReal(exec)
	require.Equal(t, statusDone, out[kStatus], "%v", out)

	var result writerResult

	require.NoError(t, json.Unmarshal([]byte(str(t, out[kOutput])), &result))
	require.Equal(t, "data", result.ResultWriterDetails.Bucket)

	var manifest map[string]any

	written := l.s3(http.MethodGet, "/data/"+result.ResultWriterDetails.Key, "")
	require.NoError(t, json.Unmarshal([]byte(written), &manifest))
	require.Equal(t, map[string]any{
		"DestinationBucket": "data", "MapRunArn": result.MapRunArn,
		"ResultFiles": map[string]any{statusFailed: []any{}, "PENDING": []any{}, statusDone: []any{}},
	}, manifest)
}

// writerResult is the output of a Map state with a ResultWriter.
type writerResult struct {
	MapRunArn           string        `json:"MapRunArn"`
	ResultWriterDetails writerDetails `json:"ResultWriterDetails"`
}

type writerDetails struct {
	Bucket string `json:"Bucket"`
	Key    string `json:"Key"`
}

// awaitEndReal waits in real time until the execution has stopped running.
func (l *local) awaitEndReal(arn string) map[string]any {
	l.t.Helper()

	var out map[string]any

	require.Eventually(l.t, func() bool {
		out = l.ok(opDescribeExec, obj{kExecutionArn: arn})

		return out[kStatus] != statusRunning
	}, 10*time.Second, 5*time.Millisecond)

	return out
}

func TestDistributedMapMissingObject(t *testing.T) {
	l := withS3(t)
	l.s3(http.MethodPut, "/data", "")

	exec := l.start(l.machine("csv", csvReader, nil), `{"Bucket":"data","Key":"none.csv"}`, nil)
	out := l.awaitEndReal(exec)
	require.Equal(t, statusFailed, out[kStatus])
	require.Equal(t, "States.Runtime", out[kError])
	require.Contains(t, str(t, out[kCause]), "An error occurred (NoSuchKey) when calling the GetObject operation")
}
