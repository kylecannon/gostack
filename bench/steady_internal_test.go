package main

import (
	"context"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The loop tests that end by the clock run on synctest's, which moves only when
// every worker sleeps: a loaded machine cannot use up their window.

func Test_loop_does_not_time_a_workers_first_cycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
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
				took := time.Millisecond
				if cold {
					took = 20 * time.Millisecond
				}

				time.Sleep(took)

				return nil
			})
			rec.cycles++
		})
		require.NoError(t, err)

		// Every cycle ran and counted; the first of each worker is not in the timings.
		assert.Equal(t, int(calls.Load()), run.Cycles)
		assert.Equal(t, run.Cycles-workers, run.Ops["op"].Count)
		assert.Less(t, run.Ops["op"].P99us, int64(10_000), "the cold cycle sleeps 20 ms")
	})
}

// assertTimed checks that a short run timed an operation. A worker that ran more
// than one cycle has the timings of the others, and one that ran one keeps them.
func assertTimed(t *testing.T, run runResult, cell cellSpec, stats opStats, op string) {
	t.Helper()

	assert.Positive(t, stats.Count, "%s timed no %s (%d cycles)", cell.id(), op, run.Cycles)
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
	synctest.Test(t, func(t *testing.T) {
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
	})
}

func Test_loop_ignores_the_limit_with_more_than_one_worker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := withLoadLimit(t.Context(), loadLimit{minOps: 1, maxDuration: time.Hour})
		l := loop{workers: 2, duration: 50 * time.Millisecond, ops: []string{"fast", "slow"}}

		run, err := l.run(ctx, slowCycle)
		require.NoError(t, err)

		assert.Greater(t, run.Ops["slow"].Count, 2)
		assert.InDelta(t, 0.05, run.Seconds, 0.05)
	})
}

func Test_a_c1_cell_runs_by_timings_and_the_rest_by_time(t *testing.T) {
	spec := objectsCell(s3Payload64KiB, "", levelLow)
	assert.Equal(t, []string{"-min-ops", "1000", "-max-duration", "15s"}, spec.loadLimitArgs())
	assert.Equal(t, c1MaxDuration, spec.runLimit(2*time.Second))

	spec.Concurrency = levelMid
	assert.Empty(t, spec.loadLimitArgs())
	assert.Equal(t, 2*time.Second, spec.runLimit(2*time.Second))
}

func Test_a_persistence_on_c1_cell_runs_the_duration_so_a_save_falls_inside_it(t *testing.T) {
	spec := objectsCell(s3Payload64KiB, persistEnvS3, levelLow)

	assert.Empty(t, spec.loadLimitArgs())
	assert.Equal(t, 2*time.Second, spec.runLimit(2*time.Second))
	assert.Greater(t, defaultLoadDuration, time.Duration(persistFrequencySeconds)*time.Second,
		"a save falls inside the run only when the run outlasts the save interval")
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

// peakLiveHeap runs fn and returns the largest heap, in bytes, live after a
// collection, read every few milliseconds while it ran, less what was live
// before it started (the rest of the test binary's leftovers).
func peakLiveHeap(t *testing.T, fn func()) uint64 {
	t.Helper()

	var (
		peak atomic.Uint64
		base runtime.MemStats
	)

	runtime.GC() //nolint:revive // a live-heap reading needs a collection first
	runtime.ReadMemStats(&base)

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

	fn()
	close(stop)
	<-done

	return peak.Load() - min(peak.Load(), base.HeapAlloc)
}

// The load generator runs with the collector off and a soft limit, so the limit
// has to sit above what its heaviest cells keep live. This runs the 1 MiB cells
// at 64 workers against in-process stubs, under -race, and reads the heap after a
// collection every few milliseconds. The server's own allocations are in the
// same process, so the figure is an upper bound on the load generator's.
func Test_loadgen_heap_fits_the_memory_limit_for_s3(t *testing.T) {
	_, c := newFakeS3(t)

	var (
		run runResult
		err error
	)

	peak := peakLiveHeap(t, func() {
		run, err = objectsWorkload{}.Run(t.Context(), c, objectsCell(s3Payload1MiB, "", levelHigh), time.Second)
	})

	require.NoError(t, err)
	require.Positive(t, run.Cycles)
	t.Logf("s3 peak live heap: %d MiB", peak>>20)
	assert.Less(t, peak, uint64(loadgenMemoryLimit/2), "the limit needs twice the live heap")
}

// SQS holds the most: a 1 MiB body in flight on each of 64 workers, in requests
// and replies, over either protocol. The stub keeps nothing it is sent, so the
// reading is the load generator's.
func Test_loadgen_heap_fits_the_memory_limit_for_sqs(t *testing.T) {
	for _, proto := range []string{protoJSON, protoQuery} {
		t.Run(proto, func(t *testing.T) {
			f, c := newFakeSQS(t, payloadBody(payloadMax))

			var (
				run runResult
				err error
			)

			peak := peakLiveHeap(t, func() {
				run, err = sqsWorkload{}.Run(t.Context(), c,
					sqsCellSpec(payloadMax, queueStandard, shapeSingle, proto, "", levelHigh), time.Second)
			})

			require.NoError(t, err)
			require.Positive(t, run.Cycles)
			require.Positive(t, f.receives[proto].Load(), "the cell spoke %s", proto)
			t.Logf("sqs %s peak live heap: %d MiB", proto, peak>>20)
			assert.Less(t, peak, uint64(loadgenMemoryLimit/2), "the limit needs twice the live heap")
		})
	}
}

// runScripted runs one SQS worker against its own scripted driver for exactly
// cycles cycles: the driver cancels the context at that receive. A cycles of
// zero runs none, with the context cancelled before the loop starts.
func runScripted(t *testing.T, gets func(receive int) bool, cycles int) samples {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	if cycles == 0 {
		cancel()
	}

	var out samples

	w := &worker{
		spec: sqsCell{Payload: payloadSmall, Queue: queueStandard, Shape: shapeSingle, Proto: protoJSON, Concurrency: 2},
		drv:  &scriptedDriver{gets: gets, stopAt: cycles, cancel: cancel}, queue: "q", entry: message{body: "b"},
		out: &out,
	}
	w.run(ctx, time.Now().Add(time.Hour), 0)

	return out
}

func Test_sqs_worker_drops_its_first_cycle_once_another_completes(t *testing.T) {
	out := runScripted(t, func(int) bool { return true }, 5)

	assert.Equal(t, 5, out.cycles)
	assert.Len(t, out.del, 4, "the first delete is not timed")
	assert.Equal(t, 3, out.untimed, "the first cycle's send, receive and delete")

	run, err := summarize([]samples{out, out}, time.Second)
	require.NoError(t, err)
	assert.Equal(t, 8, run.Ops[opDelete].Count, "the run carries each worker's timed deletes")
	assert.Equal(t, 6, run.Untimed, "and each worker's untimed operations")
}

func Test_sqs_worker_keeps_its_first_cycle_when_no_other_completes(t *testing.T) {
	out := runScripted(t, func(n int) bool { return n == 1 }, 5)

	assert.Equal(t, 1, out.cycles, "only the first receive got a message")
	assert.Equal(t, 4, out.empty, "the four later cycles came back empty")
	assert.Len(t, out.del, 1, "a worker with no later completed cycle keeps its first delete")
	assert.Zero(t, out.untimed)
}

func Test_sqs_worker_whose_loop_never_runs_keeps_nothing_and_does_not_panic(t *testing.T) {
	out := runScripted(t, func(int) bool { return true }, 0)

	assert.Zero(t, out.cycles)
	assert.Zero(t, out.untimed)
	assert.Empty(t, out.del)
}

func Test_warmupSettled_with_no_warm_timings_keeps_what_it_has(t *testing.T) {
	kept, untimed := warmupSettled(0, nil, map[string][]time.Duration{"op": nil}, 0)

	assert.Equal(t, map[string][]time.Duration{"op": nil}, kept)
	assert.Zero(t, untimed)
}

func Test_limitLoadgenGC_puts_back_what_it_changed(t *testing.T) {
	const setLimit = 3 << 30

	before := debug.SetGCPercent(100)
	limit := debug.SetMemoryLimit(setLimit)

	t.Cleanup(func() {
		debug.SetGCPercent(before)
		debug.SetMemoryLimit(limit)
	})

	restore := limitLoadgenGC()

	assert.Equal(t, -1, debug.SetGCPercent(-1), "the collector is off")
	assert.Equal(t, int64(loadgenMemoryLimit), debug.SetMemoryLimit(loadgenMemoryLimit))

	restore()

	assert.Equal(t, 100, debug.SetGCPercent(100), "restore puts the percent back")
	assert.Equal(t, int64(setLimit), debug.SetMemoryLimit(-1), "restore puts the memory limit back")
}

func Test_loop_keeps_the_timings_of_a_worker_that_ran_one_cycle(t *testing.T) {
	l := loop{workers: 2, duration: 10 * time.Millisecond, ops: []string{"op"}}

	run, err := l.run(t.Context(), func(_ context.Context, _ int, rec *recorder) {
		rec.measure("op", func() error {
			time.Sleep(40 * time.Millisecond)

			return nil
		})
		rec.cycles++
	})
	require.NoError(t, err)

	assert.Equal(t, 2, run.Cycles)
	assert.Equal(t, 2, run.Ops["op"].Count, "each worker ran one cycle, so its timing stays")
	assert.Zero(t, run.Untimed)
}

// A loaded machine can take the whole window to schedule a worker. These windows
// are over before any worker starts, so nothing here depends on the scheduler.
func Test_loop_runs_one_cycle_a_worker_when_the_window_is_over_before_it_starts(t *testing.T) {
	l := loop{workers: 3, duration: -time.Second, ops: []string{"op"}}
	cycle := func(_ context.Context, _ int, rec *recorder) {
		rec.measure("op", func() error { return nil })
		rec.cycles++
	}

	run, err := l.run(t.Context(), cycle)
	require.NoError(t, err)
	assert.Equal(t, 3, run.Cycles)
	assert.Equal(t, 3, run.Ops["op"].Count)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = l.run(ctx, cycle)
	require.ErrorIs(t, err, errNoCycle, "a cancelled run starts no cycle")
}

// A run of no length is a mistake in the flags. It must not answer with the one
// cycle every worker runs.
func Test_a_run_of_no_length_is_refused(t *testing.T) {
	for _, length := range []string{"0s", "-1s"} {
		_, err := parseOptions([]string{"-duration=" + length})
		require.ErrorContains(t, err, "-duration "+length)

		_, err = parseCell([]string{"-duration=" + length})
		require.ErrorContains(t, err, "-duration "+length)

		_, err = parseCell([]string{"-min-ops=1", "-max-duration=" + length})
		require.ErrorContains(t, err, "-max-duration "+length)
	}
}

// oneMessage is a driver whose every receive takes one message.
type oneMessage struct{}

func (oneMessage) send(context.Context, string, []message) error { return nil }

func (oneMessage) receive(context.Context, string, int, int) ([]string, error) {
	return []string{"handle"}, nil
}

func (oneMessage) remove(context.Context, string, []string) error { return nil }

func Test_an_SQS_worker_runs_one_cycle_when_the_window_is_over_before_it_starts(t *testing.T) {
	var out samples

	w := &worker{drv: oneMessage{}, out: &out}
	w.run(t.Context(), time.Now().Add(-time.Second), 0)

	assert.Equal(t, 1, out.cycles)
	assert.Len(t, out.send, 1)
}

func Test_summarizeCell_keeps_a_run_without_timings_out_of_the_spread(t *testing.T) {
	runs := []runResult{
		{Cycles: 4, Ops: map[string]opStats{"op": {Count: 200, P50us: 100, P99us: 300}}},
		{Cycles: 4, Ops: map[string]opStats{"op": {}}},
	}

	cell := summarizeCell(objectsCell(s3Payload64KiB, "", levelLow), runs)

	assert.InDelta(t, 100, cell.Ops["op"].P50us.Min, 0, "the run with no timings is not a latency of zero")
	assert.Zero(t, cell.Ops["op"].MinCount)
	assert.Equal(t, []string{"run 2: 4 cycles completed with no timing of op"}, cell.Warnings)
}

func Test_opsPerSec_counts_the_untimed_operations(t *testing.T) {
	run := runResult{Seconds: 2, Untimed: 4, Ops: map[string]opStats{"op": {Count: 6}}}

	assert.InDelta(t, 5, run.opsPerSec(), 0)
}
