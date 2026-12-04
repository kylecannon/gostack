package logsink_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/logsink"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/stretchr/testify/require"
)

// sinkKeep is how many bytes of events a cell writes before it empties Logs,
// untimed, so that a long run does not grow the heap without bound.
const sinkKeep = 64 << 20

// BenchmarkPut writes a batch of 128-byte lines through the sink to a stream
// of each caller's own, as Lambda writes the output of an invocation. At
// concurrency 16 one iteration is 16 simultaneous Puts. The largest cell, 100
// lines at 16 callers, took 2.1 to 2.4 ms in a 4 CPU container.
func BenchmarkPut(b *testing.B) {
	for _, batch := range []int{1, 10, 100} {
		for _, workers := range []int{1, 16} {
			b.Run(fmt.Sprintf("batch=%d/concurrency=%d", batch, workers), func(b *testing.B) {
				benchPut(b, batch, workers)
			})
		}
	}
}

func benchPut(b *testing.B, batch, workers int) {
	p := logs.New()
	settings := func() gateway.Settings { return gateway.Settings{Listen: []string{"0.0.0.0:4566"}} }

	g, err := gateway.New(settings, []service.Registration{p.Registration()}, nil, nil)
	require.NoError(b, err)

	sink := logsink.New()
	sink.Bind(g.Handler())

	message := strings.Repeat("x", 128)
	batches := make([][]logsink.Event, workers)

	for worker := range batches {
		batches[worker] = make([]logsink.Event, batch)
	}

	put := func(worker int) error {
		at := time.Now()
		for i := range batches[worker] {
			batches[worker][i] = logsink.Event{Timestamp: at, Message: message}
		}

		return sink.Put(b.Context(), account, region, group, fmt.Sprintf("worker-%d", worker), batches[worker])
	}

	// The first Put of each stream creates its group and stream, untimed.
	create := func() {
		for worker := range workers {
			require.NoError(b, put(worker))
		}
	}

	create()

	kept, size := 0, batch*len(message)*workers
	errs := make([]error, workers)

	b.SetBytes(int64(size))
	b.ReportAllocs()

	for b.Loop() {
		var wg sync.WaitGroup

		for worker := range workers {
			wg.Go(func() { errs[worker] = put(worker) })
		}

		wg.Wait()

		for _, err := range errs {
			require.NoError(b, err)
		}

		if kept += size; kept > sinkKeep {
			b.StopTimer()
			p.Reset("", "")
			create()
			kept = 0
			b.StartTimer()
		}
	}
}
