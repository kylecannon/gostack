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
}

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
// is UTF-8, so its payload axis is 1 KiB alone.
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

		b.Run(name, func(b *testing.B) { benchInvoke(b, c) })
	}
}

// invokeCells are BenchmarkInvoke's cells.
func invokeCells() []invokeCell {
	var cells []invokeCell

	sizes := []struct {
		name string
		size int
	}{{"1KiB", 1 << 10}, {"64KiB", 64 << 10}}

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

	return cells
}

func benchInvoke(b *testing.B, cell invokeCell) {
	fake := newFakeEngine()
	p, c, lp := newInvokerWithLogs(b, fake, time.Hour)

	c.create("bench", zipOf(b, "x"), nil)
	c.active("bench")

	payload := `{"pad":"` + strings.Repeat("x", cell.size) + `"}`
	url := c.url + functionsPath + "/bench/invocations"
	invoke := func(int) error { return invokeOnce(url, payload, cell.kind) }
	sync := func(int) error { return invokeOnce(url, payload, kindSync) }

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

// invokeOnce invokes the function at url with the invocation type kind and
// fails on any answer but the one kind gives: the payload, 202 or 204.
func invokeOnce(url, payload, kind string) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build the invocation: %w", err)
	}

	req.Header.Set("Authorization", benchAuth)
	req.Header.Set("X-Amz-Invocation-Type", kind)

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
