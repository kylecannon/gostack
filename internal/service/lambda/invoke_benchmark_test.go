package lambda_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/container"
	"github.com/kylecannon/gostack/internal/service/lambda"
)

// The invocation types.
const (
	kindSync   = "RequestResponse"
	kindEvent  = "Event"
	kindDryRun = "DryRun"
)

// invokeCell is one cell of BenchmarkInvoke.
type invokeCell struct {
	// kind is the invocation type.
	kind string
	// cold starts a container for every invocation.
	cold    bool
	payload string
	size    int
	workers int
	// options is what the cell adds to a plain invocation: optFlags sets
	// LAMBDA_DOCKER_FLAGS, which a container's start parses, optTrace
	// sends a caller's X-Amzn-Trace-Id, which each invocation parses,
	// optReserved reserves the function's concurrency, which each
	// invocation's lease checks, optProvisioned invokes a version that
	// runs on provisioned concurrency, and optImage invokes an Image
	// function, whose image's configuration each start reads.
	options string
}

// The options of a cell.
const (
	optFlags       = "docker-flags"
	optTrace       = "trace-header"
	optReserved    = "reserved-concurrency"
	optProvisioned = "provisioned-concurrency"
	optImage       = "image"
)

// benchConcurrencyLimit is the reservation and the provisioned concurrency of
// the concurrency cells: room for every caller of the widest cell.
const benchConcurrencyLimit = 16

// benchFlags is the LAMBDA_DOCKER_FLAGS of an optFlags cell: one of each kind
// of flag the lambda_ tests set.
const benchFlags = "-e FOO=bar -e BAZ=qux --ulimit nofile=1024:1024 --add-host db:10.0.0.9 -l team=a " +
	"-v /host:/ctr:ro --dns 10.0.0.2"

// benchTrace is the caller's trace header of an optTrace cell.
const benchTrace = "Root=1-3152b799-8954dae64eda91bc9a23a7e8;Parent=7fa8c0f79203be72;Sampled=0;Lineage=a87bd80c:0"

// BenchmarkInvoke is an Invoke through the gateway, over loopback HTTP, of a
// function whose containers are the in-process fake of lambda-runtime-init
// (fake-engine_test.go): what gostack adds to an invocation, without Docker.
// Sub-benchmark names carry the axes, for example
//
//	BenchmarkInvoke/type=RequestResponse/start=cold/payload=1KiB/concurrency=16
//
// type=RequestResponse waits for the result. start=cold starts a container
// for every invocation, and removes the idle ones, untimed, before each
// iteration; start=warm reuses idle containers. At concurrency 16 one
// iteration is 16 simultaneous invocations of one function, which keeps 16
// containers. The output, which the fake writes as the payload, goes to
// CloudWatch Logs. A real cold start adds Docker's create and start and the
// runtime's own init, 0.3 to 1 s, which no micro benchmark can hold under the
// gate's 10 ms. type=Event times the 202, on warm containers; the
// invocations it queued run out, untimed, after each iteration. type=DryRun
// times the 204, which starts nothing and reads the payload only to check it
// is UTF-8, so its payload axis is 1 KiB alone. options=docker-flags starts
// cold containers with LAMBDA_DOCKER_FLAGS set, and options=trace-header
// sends a caller's X-Amzn-Trace-Id to warm ones, at 1 KiB.
// options=reserved-concurrency invokes a function that reserved 16
// executions, and options=provisioned-concurrency its version 1 with 16
// provisioned, warm, at 1 KiB: each invocation takes a lease that counts
// against them. type=Event with options=reserved-concurrency times the 202
// of an Event that takes its first try's lease against the reservation
// before it answers. options=image starts cold containers of an Image
// function, from an image the daemon has, at 1 KiB.
//
// Cells left out, by the 8 ms limit of docs/standards.md: RequestResponse at
// 64 KiB and 16 callers (8.7 ms warm and 9.3 ms cold on 4 CPUs under Linux),
// and RequestResponse's maximum payload, 6 MB, which at 3 ms a cold 64 KiB
// invocation is far over it. Event's maximum, 1 MB, is left out with it so
// the two types share one payload axis, which the 64 KiB cells cover.
//
// Each invoke opens a new connection to the init, as LocalStack's does, so on
// macOS, whose loopback has 16k ports held 30 s in TIME_WAIT, a run of
// several counts runs out of ports; run it under Linux as docs/standards.md
// says.
func BenchmarkInvoke(b *testing.B) {
	for _, c := range invokeCells() {
		name := "type=" + c.kind
		if c.kind == kindSync {
			name += "/start=" + map[bool]string{true: "cold", false: "warm"}[c.cold]
		}

		name += fmt.Sprintf("/payload=%s/concurrency=%d", c.payload, c.workers)
		if c.options != "" {
			name += "/options=" + c.options
		}

		b.Run(name, func(b *testing.B) { benchInvoke(b, c) })
	}
}

// invokeCells are BenchmarkInvoke's cells.
func invokeCells() []invokeCell {
	var cells []invokeCell

	small := struct {
		name string
		size int
	}{"1KiB", 1 << 10}
	sizes := []struct {
		name string
		size int
	}{small, {"64KiB", 64 << 10}}

	for _, kind := range []string{kindSync, kindEvent, kindDryRun} {
		for _, cold := range []bool{true, false} {
			if cold && kind != kindSync {
				continue
			}

			for _, s := range sizes {
				for _, workers := range []int{1, 16} {
					if s.size > 1<<10 && ((workers > 1 && kind == kindSync) || kind == kindDryRun) {
						continue
					}

					cells = append(cells, invokeCell{kind: kind, cold: cold, payload: s.name, size: s.size, workers: workers})
				}
			}
		}
	}

	// The flags and an image's configuration are read at a container's
	// start, so their cells are cold; a trace header is parsed at every
	// invocation, so its cells are warm.
	for _, workers := range []int{1, 16} {
		cells = append(cells,
			invokeCell{kind: kindSync, cold: true, payload: small.name, size: small.size, workers: workers, options: optFlags},
			invokeCell{kind: kindSync, cold: true, payload: small.name, size: small.size, workers: workers, options: optImage},
			invokeCell{kind: kindSync, payload: small.name, size: small.size, workers: workers, options: optTrace},
			invokeCell{kind: kindSync, payload: small.name, size: small.size, workers: workers, options: optReserved},
			invokeCell{kind: kindEvent, payload: small.name, size: small.size, workers: workers, options: optReserved},
			invokeCell{kind: kindSync, payload: small.name, size: small.size, workers: workers, options: optProvisioned})
	}

	return cells
}

func benchInvoke(b *testing.B, cell invokeCell) {
	fake := newFakeEngine()

	var tune func(*lambda.Settings)
	if cell.options == optFlags {
		tune = func(s *lambda.Settings) { s.DockerFlags = benchFlags }
	}

	p, c, lp := newInvokerTuned(b, fake, time.Hour, tune)

	createBench(fake, c, "bench", cell.options)
	c.active("bench")

	trace := ""
	if cell.options == optTrace {
		trace = benchTrace
	}

	name := setConcurrency(b, p, c, cell.options)

	payload := `{"pad":"` + strings.Repeat("x", cell.size) + `"}`
	url := c.url + functionsPath + "/" + name + "/invocations"
	invoke := func(int) error { return invokeOnce(url, payload, cell.kind, trace) }
	sync := func(int) error { return invokeOnce(url, payload, kindSync, trace) }

	// The first round starts the containers a warm cell reuses.
	err := fanOut(cell.workers, sync)
	if err != nil {
		b.Fatal(err)
	}

	kept, perIteration := 0, len(payload)*cell.workers

	b.SetBytes(int64(perIteration))
	b.ReportAllocs()

	for b.Loop() {
		if cell.cold {
			b.StopTimer()
			lambda.RemoveIdle(p)
			b.StartTimer()
		}

		err := fanOut(cell.workers, invoke)
		if err != nil {
			b.Fatal(err)
		}

		if cell.kind == kindEvent {
			b.StopTimer()
			lambda.WaitWork(p)
			b.StartTimer()
		}

		if kept += perIteration; kept > benchKeep {
			b.StopTimer()
			lp.Reset("", "")
			kept = 0
			b.StartTimer()
		}
	}
}

// BenchmarkInvokeAmongFunctions is a warm RequestResponse Invoke of 1 KiB
// from one caller, of a function with no reservation, in a region that holds
// 10 and then 1,000 other functions, each of which reserves 0: the lease of
// such a function checks what the region's reservations and running
// invocations leave of its 1000, which is kept as they change. It took 357 µs
// at 10 functions and 339 µs at 1,000 on an M1 Max.
func BenchmarkInvokeAmongFunctions(b *testing.B) {
	for _, functions := range []int{10, 1000} {
		b.Run(fmt.Sprintf("functions=%d", functions), func(b *testing.B) { benchInvokeAmong(b, functions) })
	}
}

func benchInvokeAmong(b *testing.B, functions int) {
	fake := newFakeEngine()
	p, c, lp := newInvokerTuned(b, fake, time.Hour, nil)

	code := zipOf(b, "x")
	for i := range functions {
		name := "other-" + strconv.Itoa(i)
		c.create(name, code, nil)
		c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf(name), obj{fieldReservedConcurrency: 0})
	}

	c.create("bench", code, nil)
	c.active("bench")

	payload := `{"pad":"` + strings.Repeat("x", 1<<10) + `"}`
	url := c.url + functionsPath + "/bench/invocations"

	// The first invocation starts the container the others reuse.
	err := invokeOnce(url, payload, kindSync, "")
	if err != nil {
		b.Fatal(err)
	}

	lambda.SettleAll(p)

	kept := 0

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()

	for b.Loop() {
		err := invokeOnce(url, payload, kindSync, "")
		if err != nil {
			b.Fatal(err)
		}

		if kept += len(payload); kept > benchKeep {
			b.StopTimer()
			lp.Reset("", "")
			kept = 0
			b.StartTimer()
		}
	}
}

// createBench creates the function name: an Image function, of an image the
// fake daemon has, for optImage, and a zip function otherwise.
func createBench(fake *fakeEngine, c *client, name, options string) {
	if options != optImage {
		c.create(name, zipOf(c.t, "x"), nil)

		return
	}

	fake.mu.Lock()
	fake.images = map[string]container.ImageConfig{imageURI: {
		Entrypoint: []string{entryScript}, Cmd: []string{appHandler}, WorkingDir: taskDir,
	}}
	fake.mu.Unlock()

	c.ok(http.StatusCreated, http.MethodPost, functionsPath, obj{
		fieldFunctionName: name, fieldRole: role, fieldPackageType: packageImage,
		fieldCode: obj{fieldImageURI: imageURI},
	})
}

// setConcurrency sets the concurrency a cell's options name on the
// function bench, and answers the name its invocations use: bench, or
// bench:1 for its provisioned version.
func setConcurrency(b *testing.B, p *lambda.Provider, c *client, options string) string {
	b.Helper()

	switch options {
	case optReserved:
		c.ok(http.StatusOK, http.MethodPut, concurrencyPathOf("bench"),
			obj{fieldReservedConcurrency: benchConcurrencyLimit})
	case optProvisioned:
		c.ok(http.StatusCreated, http.MethodPost, functionsPath+"/bench/versions", nil)
		lambda.SettleAll(p)
		c.ok(http.StatusAccepted, http.MethodPut, provisionedPathOf("bench", "1"),
			obj{fieldProvisions: benchConcurrencyLimit})
		lambda.WaitWork(p)

		got := c.ok(http.StatusOK, http.MethodGet, provisionedPathOf("bench", "1"), nil)
		if got["Status"] != statusReady {
			b.Fatalf("the provisioned concurrency is %v", got["Status"])
		}

		return "bench:1"
	default:
		return "bench"
	}

	return "bench"
}

// invokeOnce invokes the function at url with the invocation type kind, and
// the caller's trace header unless it is empty, and fails on any answer but
// the one kind gives: the payload, 202 or 204.
func invokeOnce(url, payload, kind, trace string) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build the invocation: %w", err)
	}

	req.Header.Set("Authorization", benchAuth)
	req.Header.Set("X-Amz-Invocation-Type", kind)

	if trace != "" {
		req.Header.Set("X-Amzn-Trace-Id", trace)
	}

	resp, err := loopback.Do(req)
	if err != nil {
		return fmt.Errorf("invoke: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read the answer: %w", err)
	}

	want, wantLen := map[string]int{kindEvent: http.StatusAccepted, kindDryRun: http.StatusNoContent}[kind], 0
	if want == 0 {
		want, wantLen = http.StatusOK, len(payload)
	}

	if resp.StatusCode != want || resp.Header.Get("X-Amz-Function-Error") != "" || len(body) != wantLen {
		return fmt.Errorf("invoke answered %d: %.200s", resp.StatusCode, body)
	}

	return nil
}
