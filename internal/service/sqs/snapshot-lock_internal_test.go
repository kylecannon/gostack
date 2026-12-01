package sqs

import (
	"errors"
	"runtime"
	"time"
)

// lockHoldRuns is how many times QueueLockHold copies the queue.
const lockHoldRuns = 3

// QueueLockHold is how long a save holds the lock of the provider's only queue
// to copy it, the longest of a few copies. It lets BenchmarkSnapshot, which is
// an external test, report the time that every send and receive on the queue
// waits for each flush.
//
// Each copy starts right after a collection. A copy is one sample, so a
// collection that happened to run during it would be counted as the copy's
// time. Where one falls depends on everything the benchmark allocated before,
// so a change that allocates less while filling the queue could move one into
// the copy and read as a slower save.
func QueueLockHold(p *Provider) (time.Duration, error) {
	var held time.Duration

	found := false

	p.states.Range(func(_, _ string, state *State) bool {
		state.Range(func(q *Queue) bool {
			found = true

			for range lockHoldRuns {
				runtime.GC()

				start := time.Now()

				_, _ = q.save()

				held = max(held, time.Since(start))
			}

			return false
		})

		return !found
	})

	if !found {
		return 0, errors.New("the provider holds no queue")
	}

	return held, nil
}
