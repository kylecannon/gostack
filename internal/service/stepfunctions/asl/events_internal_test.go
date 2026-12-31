package asl

import (
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// walkEvents reads x's history a page at a time from page on, and returns the
// ids of the events in the order they came.
func walkEvents(t *testing.T, x *Execution, page HistoryPage) []int64 {
	t.Helper()

	var seen []int64

	for {
		events, next, ok := x.Events(page)
		assert.True(t, ok)

		for _, ev := range events {
			seen = append(seen, *ev.Id)
		}

		if next == 0 {
			return seen
		}

		page.From = next

		yield(1)
	}
}

// Walks through the history of an execution that records events meanwhile see
// each event once and in order: forward up to the last one, and in reverse from
// where the walk began down to the first. Run it under -race with -count.
func Test_Events_whileRunning(t *testing.T) {
	const (
		walks = 12
		size  = 7
	)

	input := make([]any, 200)
	for i := range input {
		input[i] = int64(i)
	}

	synctest.Test(t, func(t *testing.T) {
		x := run(t, `{"StartAt":"M","States":{"M":{"Type":"Map","MaxConcurrency":4,"End":true,"ItemProcessor":{
			"StartAt":"P","States":{"P":{"Type":"Task","Resource":"arn:aws:states:::test:call","End":true}}}}}}`,
			Compact(input), func(*TaskCall) (any, *Failure) {
				yield(1)

				return int64(1), nil
			})

		var wg sync.WaitGroup

		for walk := range walks {
			wg.Go(func() {
				yield(walk * size)

				seen := walkEvents(t, x, HistoryPage{Size: size, Reverse: walk%2 == 1})
				if walk%2 == 1 {
					slices.Reverse(seen)
				}

				for i, id := range seen {
					assert.Equal(t, int64(i+1), id)
				}
			})
		}

		wg.Wait()
		<-x.Done()
		require.Equal(t, StatusSucceeded, x.Result().Status)
	})
}
