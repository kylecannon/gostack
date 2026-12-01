package main

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_loop_does_not_time_a_workers_first_cycle(t *testing.T) {
	const workers = 3

	var (
		calls atomic.Int64
		mu    sync.Mutex
		seen  = map[int]bool{}
	)

	l := loop{workers: workers, duration: 60 * time.Millisecond, ops: []string{"op"}}

	run, err := l.run(t.Context(), func(_ context.Context, worker int, rec *recorder) {
		calls.Add(1)

		mu.Lock()
		cold := !seen[worker]
		seen[worker] = true
		mu.Unlock()

		rec.measure("op", func() error {
			if cold {
				time.Sleep(20 * time.Millisecond)
			}

			return nil
		})
		rec.cycles++
	})
	require.NoError(t, err)

	// Every cycle ran and counted; the first of each worker is not in the timings.
	assert.Equal(t, int(calls.Load()), run.Cycles)
	assert.Equal(t, run.Cycles-workers, run.Ops["op"].Count)
	assert.Less(t, run.Ops["op"].P99us, int64(10_000), "the cold cycle sleeps 20 ms")
}

// assertTimed checks that a short run timed an operation. A worker's first cycle
// is not timed, so a run that finished one cycle a worker, a large body on a busy
// machine, has nothing to show yet.
func assertTimed(t *testing.T, run runResult, cell cellSpec, stats opStats, op string) {
	t.Helper()

	if run.Cycles > cell.Concurrency {
		assert.Positive(t, stats.Count, "%s timed no %s", cell.id(), op)
	}
}

// slowCycle times a fast operation three times and a slow one once.
func slowCycle(_ context.Context, _ int, rec *recorder) {
	for range 3 {
		rec.measure("fast", func() error { return nil })
	}

	rec.measure("slow", func() error {
		time.Sleep(50 * time.Microsecond)

		return nil
	})
	rec.cycles++
}

func Test_loop_ends_a_one_worker_cell_at_1000_timings_of_its_slowest_operation(t *testing.T) {
	ctx := withLoadLimit(t.Context(), loadLimit{minOps: c1MinOps, maxDuration: c1MaxDuration})
	l := loop{workers: 1, duration: 2 * time.Second, ops: []string{"fast", "slow"}}

	run, err := l.run(ctx, slowCycle)
	require.NoError(t, err)

	assert.Equal(t, c1MinOps, run.Ops["slow"].Count)
	assert.Equal(t, 3*c1MinOps, run.Ops["fast"].Count)
	assert.Less(t, run.Seconds, 2.0)
}

func Test_loop_ends_a_one_worker_cell_at_its_longest_duration(t *testing.T) {
	ctx := withLoadLimit(t.Context(), loadLimit{minOps: c1MinOps, maxDuration: 100 * time.Millisecond})
	l := loop{workers: 1, duration: 5 * time.Second, ops: []string{"op"}}

	run, err := l.run(ctx, func(_ context.Context, _ int, rec *recorder) {
		rec.measure("op", func() error {
			time.Sleep(5 * time.Millisecond)

			return nil
		})
		rec.cycles++
	})
	require.NoError(t, err)

	assert.Less(t, run.Ops["op"].Count, c1MinOps)
	assert.InDelta(t, 0.1, run.Seconds, 0.1)
}

func Test_loop_ignores_the_limit_with_more_than_one_worker(t *testing.T) {
	ctx := withLoadLimit(t.Context(), loadLimit{minOps: 1, maxDuration: time.Hour})
	l := loop{workers: 2, duration: 50 * time.Millisecond, ops: []string{"fast", "slow"}}

	run, err := l.run(ctx, slowCycle)
	require.NoError(t, err)

	assert.Greater(t, run.Ops["slow"].Count, 2)
	assert.InDelta(t, 0.05, run.Seconds, 0.05)
}

func Test_a_c1_cell_runs_by_timings_and_the_rest_by_time(t *testing.T) {
	spec := objectsCell(s3Payload64KiB, "", levelLow)
	assert.Equal(t, []string{"-min-ops", "1000", "-max-duration", "30s"}, spec.loadLimitArgs())
	assert.Equal(t, c1MaxDuration, spec.runLimit(2*time.Second))

	spec.Concurrency = levelMid
	assert.Empty(t, spec.loadLimitArgs())
	assert.Equal(t, 2*time.Second, spec.runLimit(2*time.Second))
}

func Test_summarizeCell_keeps_the_fewest_timings_of_a_run_and_the_run_length(t *testing.T) {
	runs := []runResult{
		{Seconds: 3, Ops: map[string]opStats{"op": {Count: 1000}}},
		{Seconds: 5, Ops: map[string]opStats{"op": {Count: 40}}},
		{Seconds: 4, Ops: map[string]opStats{"op": {Count: 700}}},
	}

	cell := summarizeCell(objectsCell(s3Payload64KiB, "", levelLow), runs)

	assert.Equal(t, 40, cell.Ops["op"].MinCount)
	assert.Equal(t, 1740, cell.Ops["op"].Count)
	assert.InDelta(t, 4, cell.Seconds.Median, 0)
}

// The load generator runs with the collector off and a soft limit, so the limit
// has to sit above what its heaviest cell keeps live. This runs that cell, 64
// workers on 1 MiB bodies, against an in-process S3 stub and reads the heap after
// a collection every few milliseconds.
func Test_loadgen_heap_fits_the_memory_limit(t *testing.T) {
	_, c := newFakeS3(t)

	var peak atomic.Uint64

	stop := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)

		var m runtime.MemStats

		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
				runtime.GC()
				runtime.ReadMemStats(&m)

				if m.HeapAlloc > peak.Load() {
					peak.Store(m.HeapAlloc)
				}
			}
		}
	}()

	run, err := objectsWorkload{}.Run(t.Context(), c, objectsCell(s3Payload1MiB, "", levelHigh), time.Second)

	close(stop)
	<-done

	require.NoError(t, err)
	require.Positive(t, run.Cycles)
	t.Logf("peak live heap: %d MiB", peak.Load()>>20)
	assert.Less(t, peak.Load(), uint64(loadgenMemoryLimit/2), "the limit needs twice the live heap")
}
