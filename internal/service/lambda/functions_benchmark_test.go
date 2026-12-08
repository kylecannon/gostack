package lambda_test

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/lambda"
	"github.com/stretchr/testify/require"
)

// The control plane benchmark matrix (docs/standards.md, "Benchmarks"): each
// operation through the real gateway handler, with no network between.
// Sub-benchmark names carry the axes, for example
//
//	BenchmarkCreateFunction/persist=on/payload=64KiB/concurrency=16
//
// At concurrency 16 one iteration is 16 simultaneous calls, so ns/op is per
// sixteen calls. Lambda speaks rest-json alone, so there is no protocol axis.
// A package read from S3 goes through internal/inproc to the S3 provider,
// whose GetObject has its own matrix; the zip in the request is the path
// measured here. Transitions never end on their own in a cell: the delay is
// an hour, and a cell that changes a function again first ends them, untimed
// (lambda.SettleAll).

const (
	benchAuth = "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/lambda/aws4_request, " +
		"SignedHeaders=host, Signature=x"
	// benchKeep is how many package bytes a create cell stores before it
	// empties Lambda, untimed, so a long run does not fill the disk or grow
	// the heap without bound.
	benchKeep = 64 << 20
	// benchBudget is the most package bytes one iteration of a cell sends. It
	// leaves out 64 KiB at 64 callers, 4 MiB an iteration, and the 50 MiB zip
	// LocalStack takes at most. The largest cells it keeps took, on an
	// M-series Mac, a pre-check the gate's runners overrule
	// (docs/standards.md): 1 MiB at one caller 2.9 to 6.4 ms, 64 KiB at 16
	// callers 0.7 to 5.6 ms.
	benchBudget = 1 << 20
)

var (
	benchConcurrency = []int{1, 16, 64}
	// benchPayloads are a small package, two medium ones and the largest
	// within the budget.
	benchPayloads = []struct {
		name string
		size int
	}{{"1KiB", 1 << 10}, {"64KiB", 64 << 10}, {"256KiB", 256 << 10}, {"1MiB", 1 << 20}}
)

// sink is a ResponseWriter that keeps the status and drops the body.
type sink struct {
	header http.Header
	status int
}

func newSink() *sink { return &sink{header: http.Header{}, status: http.StatusOK} }

func (s *sink) Header() http.Header { return s.header }

func (s *sink) WriteHeader(status int) { s.status = status }

func (*sink) Write(p []byte) (int, error) { return len(p), nil }

// benchLambda is a provider behind the gateway handler, with persistence on
// or off.
type benchLambda struct {
	p *lambda.Provider
	h http.Handler
}

func newBenchLambda(b *testing.B, persisted bool) *benchLambda {
	b.Helper()

	return newBenchLambdaWith(b, persisted)
}

// newBenchLambdaWith is newBenchLambda with the services of extra served
// beside Lambda and every service bound to the gateway, so that Lambda's
// calls to them go through it.
//
//nolint:revive // flag-parameter: persisted is the persistence axis of the matrix.
func newBenchLambdaWith(b *testing.B, persisted bool, extra ...service.Registration) *benchLambda {
	b.Helper()

	p := lambda.New(func() lambda.Settings { return lambda.Settings{} }, func(string) {})
	lambda.SetTransitionDelay(p, time.Hour)
	b.Cleanup(func() { p.Close(context.Background()) })

	// The persisted rows go through a real engine whose save is an hour away,
	// with the packages in its assets, so they measure what a call adds by
	// storing there and marking Lambda dirty, not the save.
	var eng gateway.Dirtier

	if persisted {
		engine := persist.New(persist.Config{
			PersistVarSet: true, BaseDir: b.TempDir(), Frequency: time.Hour,
			MountDetector: func(string) bool { return false },
		})
		engine.Register(lambdaName, p.Registration().Persist)

		assets, err := engine.Assets(lambdaName)
		require.NoError(b, err)
		require.NoError(b, engine.Load(context.Background()))
		p.UseBlobs(persist.NewBlobStore(assets))
		b.Cleanup(func() { require.NoError(b, engine.Close(context.Background())) })

		eng = engine
	}

	settings := func() gateway.Settings { return gateway.Settings{Listen: []string{listenAddr}} }

	regs := append([]service.Registration{p.Registration()}, extra...)

	g, err := gateway.New(settings, regs, nil, eng)
	require.NoError(b, err)

	if len(extra) > 0 {
		for _, reg := range regs {
			if reg.Bind != nil {
				reg.Bind(g.Handler())
			}
		}

		for _, reg := range extra {
			if reg.Close != nil {
				b.Cleanup(func() { reg.Close(context.Background()) })
			}
		}
	}

	return &benchLambda{p: p, h: g.Handler()}
}

// send serves one call and fails on any status but want.
func (l *benchLambda) send(w *sink, method, path string, body []byte, want int) error {
	req, err := http.NewRequestWithContext(context.Background(), method, "http://localhost:4566"+path,
		bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build %s %s: %w", method, path, err)
	}

	req.Header = lambdaHeader()
	w.status = http.StatusOK
	clear(w.header)
	l.h.ServeHTTP(w, req)

	if w.status != want {
		return fmt.Errorf("%s %s answered %d", method, path, w.status)
	}

	return nil
}

// lambdaHeader is the header of a signed Lambda call with a json body.
func lambdaHeader() http.Header {
	return http.Header{headerAuthorization: {benchAuth}, "Content-Type": {"application/json"}}
}

// must is send in setup, where a failure ends the benchmark.
func (l *benchLambda) must(b *testing.B, method, path string, body any, want int) {
	b.Helper()

	var raw []byte

	if body != nil {
		var err error

		raw, err = json.Marshal(body)
		require.NoError(b, err)
	}

	require.NoError(b, l.send(newSink(), method, path, raw, want))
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

// benchZip is a zip that holds size random bytes, stored, so the package is
// about size bytes long.
func benchZip(b *testing.B, size int) []byte {
	b.Helper()

	var buf bytes.Buffer

	z := zip.NewWriter(&buf)
	w, err := z.CreateHeader(&zip.FileHeader{Name: "index.py", Method: zip.Store})
	require.NoError(b, err)

	content := make([]byte, size)
	_, _ = rand.Read(content)
	_, err = w.Write(content)
	require.NoError(b, err)
	require.NoError(b, z.Close())

	return buf.Bytes()
}

// workerName is the function of a worker's own.
func workerName(worker int) string { return "bench-" + strconv.Itoa(worker) }

// cellName joins a cell's axes, with persist=on first when it is on.
//
//nolint:revive // flag-parameter: persisted is the persistence axis of the matrix.
func cellName(persisted bool, axes string) string {
	if persisted {
		return "persist=on/" + axes
	}

	return axes
}

// benchLayerCounts are the layer axis of the create and update cells: one
// layer, and the 5 a function may name at most. Each layer is 1 KiB.
var benchLayerCounts = []int{1, 5}

// BenchmarkCreateFunction creates a function per caller in each iteration,
// across the payload axis, with persistence off and then on. The layers=N
// cells, at 1 KiB and 1 and 16 callers, name N layer versions, which a
// create looks up and keeps the packages of.
func BenchmarkCreateFunction(b *testing.B) {
	for _, persisted := range []bool{false, true} {
		for _, payload := range benchPayloads {
			for _, workers := range benchConcurrency {
				if payload.size*workers > benchBudget {
					continue
				}

				name := cellName(persisted, fmt.Sprintf("payload=%s/concurrency=%d", payload.name, workers))
				b.Run(name, func(b *testing.B) { benchCreate(b, persisted, payload.size, workers, 0) })
			}
		}

		for _, layers := range benchLayerCounts {
			for _, workers := range []int{1, 16} {
				name := cellName(persisted, fmt.Sprintf("payload=1KiB/concurrency=%d/layers=%d", workers, layers))
				b.Run(name, func(b *testing.B) { benchCreate(b, persisted, 1<<10, workers, layers) })
			}
		}
	}
}

// publishBenchLayers publishes count layers of 1 KiB, untimed, and answers
// the ARNs of their first versions.
func publishBenchLayers(b *testing.B, l *benchLambda, count int) []string {
	b.Helper()

	body := layerPublish(benchZip(b, 1<<10))
	arns := make([]string, 0, count)

	for i := range count {
		name := "bench-layer-" + strconv.Itoa(i)
		l.must(b, http.MethodPost, layersPath+"/"+name+"/versions", body, http.StatusCreated)
		arns = append(arns, layerPrefix+name+":1")
	}

	return arns
}

func benchCreate(b *testing.B, persisted bool, size, workers, layers int) {
	l := newBenchLambda(b, persisted)
	code := benchZip(b, size)
	sinks := make([]*sink, workers)
	arns := publishBenchLayers(b, l, layers)
	// Each worker sends the same body but for its name, which the loop sets.
	create := obj{
		fieldRuntime: runtimePython, fieldRole: role, fieldHandler: handlerIndex, fieldCode: obj{fieldZipFile: code},
	}
	if layers > 0 {
		create[fieldLayers] = arns
	}

	prefix, err := json.Marshal(create)
	require.NoError(b, err)

	for worker := range workers {
		sinks[worker] = newSink()
	}

	kept, round := 0, 0

	b.SetBytes(int64(len(code) * workers))
	b.ReportAllocs()

	for b.Loop() {
		round++

		err := fanOut(workers, func(worker int) error {
			body := append([]byte(`{"FunctionName":"`+workerName(worker)+"-"+strconv.Itoa(round)+`",`),
				prefix[1:]...)

			return l.send(sinks[worker], http.MethodPost, functionsPath, body, http.StatusCreated)
		})
		require.NoError(b, err)

		if kept += len(code) * workers; kept > benchKeep {
			b.StopTimer()
			lambda.SettleAll(l.p)
			l.p.Reset("", "")
			// The reset took the layers too; they come back as the same
			// first versions.
			publishBenchLayers(b, l, layers)

			kept = 0
			b.StartTimer()
		}
	}
}

// BenchmarkUpdateFunctionCode replaces the package of each caller's own
// function in each iteration, across the payload axis, with persistence off
// and then on. The update before it is ended, untimed.
func BenchmarkUpdateFunctionCode(b *testing.B) {
	for _, persisted := range []bool{false, true} {
		for _, payload := range benchPayloads {
			for _, workers := range benchConcurrency {
				// With persistence on, an update writes one asset and removes
				// another; at 64 callers that took 10.9 to 11.6 ms on an
				// M-series Mac, so it stops at 16.
				if payload.size*workers > benchBudget || (persisted && workers > 16) {
					continue
				}

				name := cellName(persisted, fmt.Sprintf("payload=%s/concurrency=%d", payload.name, workers))
				b.Run(name, func(b *testing.B) { benchUpdateCode(b, persisted, payload.size, workers) })
			}
		}
	}
}

func benchUpdateCode(b *testing.B, persisted bool, size, workers int) {
	l := newBenchLambda(b, persisted)
	code := benchZip(b, size)

	body, err := json.Marshal(obj{fieldZipFile: code})
	require.NoError(b, err)

	sinks := make([]*sink, workers)

	for worker := range workers {
		l.must(b, http.MethodPost, functionsPath, zipBody(workerName(worker), code), http.StatusCreated)
		sinks[worker] = newSink()
	}

	b.SetBytes(int64(len(code) * workers))
	b.ReportAllocs()

	for b.Loop() {
		b.StopTimer()
		lambda.SettleAll(l.p)
		b.StartTimer()

		err := fanOut(workers, func(worker int) error {
			return l.send(sinks[worker], http.MethodPut, functionsPath+"/"+workerName(worker)+"/code", body,
				http.StatusOK)
		})
		require.NoError(b, err)
	}
}

// BenchmarkUpdateFunctionConfiguration changes the timeout and environment
// of each caller's own function in each iteration, with persistence off and
// then on.
func BenchmarkUpdateFunctionConfiguration(b *testing.B) {
	for _, persisted := range []bool{false, true} {
		for _, workers := range benchConcurrency {
			b.Run(cellName(persisted, fmt.Sprintf("concurrency=%d", workers)), func(b *testing.B) {
				l := newBenchLambda(b, persisted)
				code := benchZip(b, 1<<10)
				sinks := make([]*sink, workers)

				for worker := range workers {
					l.must(b, http.MethodPost, functionsPath, zipBody(workerName(worker), code), http.StatusCreated)
					sinks[worker] = newSink()
				}

				body := []byte(`{"Timeout":30,"Environment":{"Variables":{"STAGE":"bench","LEVEL":"debug"}}}`)

				b.ReportAllocs()

				for b.Loop() {
					b.StopTimer()
					lambda.SettleAll(l.p)
					b.StartTimer()

					err := fanOut(workers, func(worker int) error {
						return l.send(sinks[worker], http.MethodPut,
							functionsPath+"/"+workerName(worker)+"/configuration", body, http.StatusOK)
					})
					require.NoError(b, err)
				}
			})
		}

		for _, layers := range benchLayerCounts {
			for _, workers := range []int{1, 16} {
				name := cellName(persisted, fmt.Sprintf("concurrency=%d/layers=%d", workers, layers))
				b.Run(name, func(b *testing.B) { benchUpdateLayers(b, persisted, workers, layers) })
			}
		}
	}
}

// benchUpdateLayers sets the Layers of each caller's own function in each
// iteration, between the first and the second versions of the same layers:
// each update looks the new versions up, and then looks for anything else
// that names the packages it took off, under the transfer lock held for
// writing.
func benchUpdateLayers(b *testing.B, persisted bool, workers, layers int) {
	l := newBenchLambda(b, persisted)
	first := publishBenchLayers(b, l, layers)
	publishBenchLayers(b, l, layers)

	second := make([]string, 0, layers)
	for _, arn := range first {
		second = append(second, strings.TrimSuffix(arn, ":1")+":2")
	}

	bodies := make([][]byte, 2)
	for i, arns := range [][]string{second, first} {
		var err error

		bodies[i], err = json.Marshal(obj{fieldLayers: arns})
		require.NoError(b, err)
	}

	code := benchZip(b, 1<<10)
	sinks := make([]*sink, workers)

	for worker := range workers {
		create := zipBody(workerName(worker), code)
		create[fieldLayers] = first
		l.must(b, http.MethodPost, functionsPath, create, http.StatusCreated)
		sinks[worker] = newSink()
	}

	round := 0

	b.ReportAllocs()

	for b.Loop() {
		b.StopTimer()
		lambda.SettleAll(l.p)
		b.StartTimer()

		body := bodies[round%2]
		round++

		err := fanOut(workers, func(worker int) error {
			return l.send(sinks[worker], http.MethodPut, functionsPath+"/"+workerName(worker)+"/configuration", body,
				http.StatusOK)
		})
		require.NoError(b, err)
	}
}

// BenchmarkDeleteFunction deletes each caller's function, created again
// untimed before each iteration, in a region that holds 10 and then 1,000
// other functions, with persistence off and then on. layers=1 deletes
// functions that name a layer version: each delete then takes the transfer
// lock for writing and walks every function's versions for another that
// names the layer's package, which the others do not, before it finds the
// layer version itself, so at concurrency 16 the deletes wait on each
// other. layers=0 takes neither. On an M1 Max, at 1,000 functions with
// persistence off, a delete took 24 µs with layers=0 and 89 to 92 µs with
// layers=1 at one caller, and 16 deletes 0.13 ms and 0.76 to 0.83 ms at 16;
// the slowest cell, persisted at 16 callers with layers=1, took 2.3 ms.
func BenchmarkDeleteFunction(b *testing.B) {
	for _, persisted := range []bool{false, true} {
		for _, functions := range []int{10, 1000} {
			for _, workers := range []int{1, 16} {
				for _, layers := range []int{0, 1} {
					name := cellName(persisted,
						fmt.Sprintf("functions=%d/concurrency=%d/layers=%d", functions, workers, layers))
					b.Run(name, func(b *testing.B) { benchDeleteFunction(b, persisted, functions, workers, layers) })
				}
			}
		}
	}
}

func benchDeleteFunction(b *testing.B, persisted bool, functions, workers, layers int) {
	l := newBenchLambda(b, persisted)
	code := benchZip(b, 1<<10)

	for i := range functions {
		l.must(b, http.MethodPost, functionsPath, zipBody("other-"+strconv.Itoa(i), code), http.StatusCreated)
	}

	var layerARNs []string
	if layers > 0 {
		layerARNs = publishBenchLayers(b, l, layers)
	}

	creates := make([][]byte, workers)
	sinks := make([]*sink, workers)

	for worker := range workers {
		create := zipBody(workerName(worker), code)
		if layers > 0 {
			create[fieldLayers] = layerARNs
		}

		body, err := json.Marshal(create)
		require.NoError(b, err)

		creates[worker] = body
		sinks[worker] = newSink()
	}

	b.ReportAllocs()

	for b.Loop() {
		b.StopTimer()
		require.NoError(b, fanOut(workers, func(worker int) error {
			return l.send(sinks[worker], http.MethodPost, functionsPath, creates[worker], http.StatusCreated)
		}))
		b.StartTimer()

		require.NoError(b, fanOut(workers, func(worker int) error {
			return l.send(sinks[worker], http.MethodDelete, functionsPath+"/"+workerName(worker), nil,
				http.StatusNoContent)
		}))
	}
}

// BenchmarkReads answers GetFunction, by name and by alias, and
// GetFunctionConfiguration, at each concurrency. Reads never mark Lambda
// dirty, so they carry no persistence axis.
func BenchmarkReads(b *testing.B) {
	reads := []struct{ name, path string }{
		{"GetFunction", functionsPath + "/" + workerName(0)},
		{"GetFunction-alias", functionsPath + "/" + workerName(0) + "?Qualifier=live"},
		{"GetFunctionConfiguration", functionsPath + "/" + workerName(0) + "/configuration"},
	}

	for _, read := range reads {
		for _, workers := range []int{1, 16, 64} {
			b.Run(fmt.Sprintf("op=%s/concurrency=%d", read.name, workers), func(b *testing.B) {
				l := newBenchLambda(b, false)
				l.must(b, http.MethodPost, functionsPath, zipBody(workerName(0), benchZip(b, 1<<10)), http.StatusCreated)
				lambda.SettleAll(l.p)
				l.must(b, http.MethodPost, functionsPath+"/"+workerName(0)+"/versions", nil, http.StatusCreated)
				l.must(b, http.MethodPost, functionsPath+"/"+workerName(0)+"/aliases",
					obj{fieldName: aliasLive, fieldFunctionVersion: "1"}, http.StatusCreated)

				sinks := make([]*sink, workers)
				for worker := range workers {
					sinks[worker] = newSink()
				}

				b.ReportAllocs()

				for b.Loop() {
					err := fanOut(workers, func(worker int) error {
						return l.send(sinks[worker], http.MethodGet, read.path, nil, http.StatusOK)
					})
					require.NoError(b, err)
				}
			})
		}
	}
}

// listQueries are the query strings of BenchmarkListFunctions beside the
// plain list, with the name each adds: every version, and a MasterRegion,
// which lists the functions replicated from that region, none in gostack.
var listQueries = []struct{ query, name string }{
	{"", ""},
	{"?FunctionVersion=ALL", "/versions=all"},
	{"?MasterRegion=us-east-1&FunctionVersion=ALL", "/versions=all/options=master-region"},
}

// BenchmarkListFunctions lists the first page of 10 and of 1,000 functions,
// and every version of 10, and asks for the replicas of a MasterRegion
// among 10.
func BenchmarkListFunctions(b *testing.B) {
	for _, count := range []int{10, 1000} {
		for _, q := range listQueries {
			all := q.query != ""
			if all && count > 10 {
				continue
			}

			path, name := functionsPath+q.query, fmt.Sprintf("functions=%d", count)+q.name

			b.Run(name, func(b *testing.B) {
				l := newBenchLambda(b, false)
				code := benchZip(b, 1<<10)

				for i := range count {
					l.must(b, http.MethodPost, functionsPath, zipBody(workerName(i), code), http.StatusCreated)
				}

				lambda.SettleAll(l.p)

				if all {
					for i := range count {
						l.must(b, http.MethodPost, functionsPath+"/"+workerName(i)+"/versions", nil, http.StatusCreated)
					}
				}

				w := newSink()

				b.ReportAllocs()

				for b.Loop() {
					require.NoError(b, l.send(w, http.MethodGet, path, nil, http.StatusOK))
				}
			})
		}
	}
}

// BenchmarkPublishVersion publishes a new version of each caller's own
// function in each iteration, after an untimed configuration change gives
// $LATEST something new to publish, with persistence off and then on.
func BenchmarkPublishVersion(b *testing.B) {
	for _, persisted := range []bool{false, true} {
		for _, workers := range benchConcurrency {
			b.Run(cellName(persisted, fmt.Sprintf("concurrency=%d", workers)), func(b *testing.B) {
				l := newBenchLambda(b, persisted)
				code := benchZip(b, 1<<10)
				sinks := make([]*sink, workers)

				for worker := range workers {
					l.must(b, http.MethodPost, functionsPath, zipBody(workerName(worker), code), http.StatusCreated)
					sinks[worker] = newSink()
				}

				round := 0

				b.ReportAllocs()

				for b.Loop() {
					b.StopTimer()

					round++
					if round%1000 == 0 {
						// A function holds at most this many versions here, so
						// the heap does not grow across a long run.
						l.p.Reset("", "")

						for worker := range workers {
							l.must(b, http.MethodPost, functionsPath, zipBody(workerName(worker), code), http.StatusCreated)
						}
					}

					lambda.SettleAll(l.p)

					for worker := range workers {
						l.must(b, http.MethodPut, functionsPath+"/"+workerName(worker)+"/configuration",
							obj{fieldDescription: strconv.Itoa(round)}, http.StatusOK)
					}

					lambda.SettleAll(l.p)
					b.StartTimer()

					err := fanOut(workers, func(worker int) error {
						return l.send(sinks[worker], http.MethodPost, functionsPath+"/"+workerName(worker)+"/versions",
							nil, http.StatusCreated)
					})
					require.NoError(b, err)
				}
			})
		}
	}
}

// BenchmarkAliasAndTags updates an alias's routing and tags a function, each
// caller its own function, with persistence off and then on.
func BenchmarkAliasAndTags(b *testing.B) {
	ops := []struct {
		name   string
		method string
		path   func(worker int) string
		body   []byte
		want   int
	}{
		{
			"UpdateAlias", http.MethodPut,
			func(worker int) string { return functionsPath + "/" + workerName(worker) + "/aliases/live" },
			[]byte(`{"FunctionVersion":"2","RoutingConfig":{"AdditionalVersionWeights":{"1":0.25}}}`), http.StatusOK,
		},
		{
			"TagResource", http.MethodPost,
			func(worker int) string { return "/2017-03-31/tags/" + arnPrefix + workerName(worker) },
			[]byte(`{"Tags":{"team":"bench","stage":"dev"}}`), http.StatusNoContent,
		},
	}

	for _, op := range ops {
		for _, persisted := range []bool{false, true} {
			for _, workers := range benchConcurrency {
				name := cellName(persisted, fmt.Sprintf("op=%s/concurrency=%d", op.name, workers))
				b.Run(name, func(b *testing.B) {
					l := newBenchLambda(b, persisted)
					sinks := make([]*sink, workers)

					for worker := range workers {
						fn := workerName(worker)
						l.must(b, http.MethodPost, functionsPath, zipBody(fn, benchZip(b, 1<<10)), http.StatusCreated)
						lambda.SettleAll(l.p)
						l.must(b, http.MethodPost, functionsPath+"/"+fn+"/versions", nil, http.StatusCreated)
						l.must(b, http.MethodPut, functionsPath+"/"+fn+"/configuration", obj{fieldTimeout: 9}, http.StatusOK)
						lambda.SettleAll(l.p)
						l.must(b, http.MethodPost, functionsPath+"/"+fn+"/versions", nil, http.StatusCreated)
						l.must(b, http.MethodPost, functionsPath+"/"+fn+"/aliases",
							obj{fieldName: aliasLive, fieldFunctionVersion: "1"}, http.StatusCreated)

						sinks[worker] = newSink()
					}

					b.ReportAllocs()

					for b.Loop() {
						err := fanOut(workers, func(worker int) error {
							return l.send(sinks[worker], op.method, op.path(worker), op.body, op.want)
						})
						require.NoError(b, err)
					}
				})
			}
		}
	}

	for _, persisted := range []bool{false, true} {
		for _, workers := range []int{1, 16} {
			name := cellName(persisted, fmt.Sprintf("op=UpdateAlias/concurrency=%d/options=%s", workers, optProvisioned))
			b.Run(name, func(b *testing.B) { benchUpdateProvisionedAlias(b, persisted, workers) })
		}
	}
}

// benchUpdateProvisionedAlias points each caller's alias, which holds a
// provisioned concurrency config, at the other of its two versions in each
// iteration: the update moves the config to the new version, retiring the
// old version's environments and provisioning the new one's. No container
// engine answers, so provisioning ends FAILED on its goroutine, which the
// next iteration waits for untimed.
func benchUpdateProvisionedAlias(b *testing.B, persisted bool, workers int) {
	l := newBenchLambda(b, persisted)
	lambda.SetConnect(l.p, func(context.Context) (lambda.Engine, error) {
		return nil, errors.New("no container engine in a benchmark")
	})

	sinks := make([]*sink, workers)

	for worker := range workers {
		fn := workerName(worker)
		create := zipBody(fn, benchZip(b, 1<<10))
		create[fieldPublish] = true
		l.must(b, http.MethodPost, functionsPath, create, http.StatusCreated)
		lambda.SettleAll(l.p)
		l.must(b, http.MethodPut, functionsPath+"/"+fn+"/configuration", obj{fieldTimeout: 9}, http.StatusOK)
		lambda.SettleAll(l.p)
		l.must(b, http.MethodPost, functionsPath+"/"+fn+"/versions", nil, http.StatusCreated)
		l.must(b, http.MethodPost, functionsPath+"/"+fn+"/aliases",
			obj{fieldName: aliasLive, fieldFunctionVersion: "1"}, http.StatusCreated)
		l.must(b, http.MethodPut, provisionedPathOf(fn, aliasLive), obj{fieldProvisions: 1}, http.StatusAccepted)

		sinks[worker] = newSink()
	}

	bodies := [][]byte{[]byte(`{"FunctionVersion":"2"}`), []byte(`{"FunctionVersion":"1"}`)}
	round := 0

	b.ReportAllocs()

	for b.Loop() {
		b.StopTimer()
		lambda.WaitWork(l.p)
		b.StartTimer()

		body := bodies[round%2]
		round++

		err := fanOut(workers, func(worker int) error {
			return l.send(sinks[worker], http.MethodPut, functionsPath+"/"+workerName(worker)+"/aliases/live", body,
				http.StatusOK)
		})
		require.NoError(b, err)
	}
}
