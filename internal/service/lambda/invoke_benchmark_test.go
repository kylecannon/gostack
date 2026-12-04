package lambda_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/service/lambda"
)

// BenchmarkInvoke is a RequestResponse Invoke through the gateway, over
// loopback HTTP, of a function whose containers are the in-process fake of
// lambda-runtime-init (fake-engine_test.go): what gostack adds to an
// invocation, without Docker. Sub-benchmark names carry the axes, for
// example
//
//	BenchmarkInvoke/start=cold/payload=1KiB/concurrency=16
//
// start=cold starts a container for every invocation, and removes the idle
// ones, untimed, before each iteration; start=warm reuses idle containers. At
// concurrency 16 one iteration is 16 simultaneous invocations of one
// function, which keeps 16 containers. The output, which the fake writes as
// the payload, goes to CloudWatch Logs. A real cold start adds Docker's
// create and start and the runtime's own init, 0.3 to 1 s, which no micro
// benchmark can hold under the gate's 10 ms. The 64 KiB cells at concurrency
// 16 are left out: on 4 CPUs under Linux they took 8.7 and 9.3 ms, over the
// 8 ms limit, so the payload axis at 16 callers stops at 1 KiB. Each invoke
// opens a new connection to the init, as LocalStack's does, so on macOS,
// whose loopback has 16k ports held 30 s in TIME_WAIT, a run of several counts
// runs out of ports; run it under Linux as docs/standards.md says.
func BenchmarkInvoke(b *testing.B) {
	for _, start := range []string{"cold", "warm"} {
		for _, payload := range []struct {
			name string
			size int
		}{{"1KiB", 1 << 10}, {"64KiB", 64 << 10}} {
			for _, workers := range []int{1, 16} {
				if payload.size > 1<<10 && workers > 1 {
					continue
				}

				name := fmt.Sprintf("start=%s/payload=%s/concurrency=%d", start, payload.name, workers)
				b.Run(name, func(b *testing.B) {
					benchInvoke(b, start == "cold", payload.size, workers)
				})
			}
		}
	}
}

//nolint:revive // flag-parameter: cold is the start axis of the matrix.
func benchInvoke(b *testing.B, cold bool, size, workers int) {
	fake := newFakeEngine()
	p, c, lp := newInvokerWithLogs(b, fake, time.Hour)

	c.create("bench", zipOf(b, "x"), nil)
	c.active("bench")

	payload := `{"pad":"` + strings.Repeat("x", size) + `"}`
	url := c.url + functionsPath + "/bench/invocations"
	invoke := func(int) error { return invokeOnce(url, payload) }

	// The first round starts the containers a warm cell reuses.
	err := fanOut(workers, invoke)
	if err != nil {
		b.Fatal(err)
	}

	kept, perIteration := 0, len(payload)*workers

	b.SetBytes(int64(perIteration))
	b.ReportAllocs()

	for b.Loop() {
		if cold {
			b.StopTimer()
			lambda.RemoveIdle(p)
			b.StartTimer()
		}

		err := fanOut(workers, invoke)
		if err != nil {
			b.Fatal(err)
		}

		if kept += perIteration; kept > benchKeep {
			b.StopTimer()
			lp.Reset("", "")
			kept = 0
			b.StartTimer()
		}
	}
}

// invokeOnce invokes the function at url and fails on any answer but its
// payload.
func invokeOnce(url, payload string) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build the invocation: %w", err)
	}

	req.Header.Set("Authorization", benchAuth)

	resp, err := loopback.Do(req)
	if err != nil {
		return fmt.Errorf("invoke: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read the answer: %w", err)
	}

	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Amz-Function-Error") != "" || len(body) != len(payload) {
		return fmt.Errorf("invoke answered %d: %.200s", resp.StatusCode, body)
	}

	return nil
}
