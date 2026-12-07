package lambda_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/protocol/eventstream"
	"github.com/kylecannon/gostack/internal/service/lambda"
)

// streamOp names the operation of a BenchmarkInvokeVariants cell.
type streamOp struct {
	name string
	// path is the operation's path for the function bench.
	path string
	// want is the status it answers.
	want int
	// async marks an operation whose invocation runs after the answer.
	async bool
}

// The operations BenchmarkInvokeVariants times.
var streamOps = []streamOp{
	{
		name: "InvokeWithResponseStream", path: "/2021-11-15/functions/bench/response-streaming-invocations",
		want: http.StatusOK,
	},
	{name: "InvokeAsync", path: "/2014-11-13/functions/bench/invoke-async/", want: http.StatusAccepted, async: true},
}

// BenchmarkInvokeVariants is InvokeWithResponseStream and InvokeAsync through
// the gateway, over loopback HTTP, of a warm function on the in-process fake
// of lambda-runtime-init, as BenchmarkInvoke times Invoke. Names carry the
// axes, for example
//
//	BenchmarkInvokeVariants/op=InvokeWithResponseStream/payload=1KiB/concurrency=16
//
// InvokeWithResponseStream waits for the result and decodes the event stream
// it answers; InvokeAsync times the 202, and the invocations it queued run
// out, untimed, after each iteration.
//
// Cells left out, by the 8 ms limit of docs/standards.md: the streamed invoke
// at 64 KiB and 16 callers, which costs what RequestResponse Invoke does
// there (8.7 ms on 4 CPUs under Linux), and each operation's maximum payload,
// which the 64 KiB cells stand for.
func BenchmarkInvokeVariants(b *testing.B) {
	sizes := []struct {
		name string
		size int
	}{{size1KiB, 1 << 10}, {size64KiB, 64 << 10}}

	for _, op := range streamOps {
		for _, s := range sizes {
			for _, workers := range []int{1, 16} {
				if !op.async && s.size > 1<<10 && workers > 1 {
					continue
				}

				name := fmt.Sprintf("op=%s/payload=%s/concurrency=%d", op.name, s.name, workers)
				b.Run(name, func(b *testing.B) { benchInvokeVariant(b, op, s.size, workers) })
			}
		}
	}
}

func benchInvokeVariant(b *testing.B, op streamOp, size, workers int) {
	fake := newFakeEngine()
	p, c, lp := newInvokerTuned(b, fake, time.Hour, nil)

	c.create("bench", zipOf(b, "x"), nil)
	c.active("bench")

	payload := `{"pad":"` + strings.Repeat("x", size) + `"}`
	sync := c.url + functionsPath + "/bench/invocations"

	// The first round starts the containers the cell reuses.
	err := fanOut(workers, func(int) error { return invokeOnce(sync, payload, kindSync, "") })
	if err != nil {
		b.Fatal(err)
	}

	url := c.url + op.path
	call := func(int) error { return callVariant(url, payload, op) }
	kept, perIteration := 0, len(payload)*workers

	b.SetBytes(int64(perIteration))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(workers, call)
		if err != nil {
			b.Fatal(err)
		}

		if op.async {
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

// callVariant calls op at url with payload and fails on any answer but its
// status, or, for a stream, on one that is not the payload chunk and the
// completion.
func callVariant(url, payload string, op streamOp) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, strings.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build the call: %w", err)
	}

	req.Header.Set("Authorization", benchAuth)

	resp, err := loopback.Do(req)
	if err != nil {
		return fmt.Errorf("call: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != op.want {
		body, _ := io.ReadAll(resp.Body)

		return fmt.Errorf("%s answered %d: %.200s", op.name, resp.StatusCode, body)
	}

	if op.async {
		_, err = io.Copy(io.Discard, resp.Body)

		return err //nolint:wrapcheck // a benchmark's own read
	}

	events, err := eventstream.Decode(resp.Body)
	if err != nil {
		return fmt.Errorf("decode the stream: %w", err)
	}

	if len(events) != 2 || len(events[0].Payload) != len(payload) {
		return fmt.Errorf("the stream has %d events", len(events))
	}

	return nil
}
