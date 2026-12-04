package logs_test

import (
	"bytes"
	"fmt"
	"sync"
	"testing"

	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/stretchr/testify/require"
)

// TestConcurrentPutsKeepOrder runs puts to one stream and to separate streams
// of a group at once, with snapshots, reads and stream creation beside them.
// The lock order is the State's, then a stream's: a put holds the State's for
// reading and its stream's for writing. Run it under -race with -count.
//
// Every event must be stored once, each stream in (timestamp, eventId) order,
// with no eventId used twice in the group.
func TestConcurrentPutsKeepOrder(t *testing.T) {
	const (
		writers = 8
		batches = 20
		perPut  = 5
	)

	p := logs.New()
	c := newClient(t, p)
	c.group(groupA, nameShared)

	base := now() - 60_000

	var wg sync.WaitGroup

	for w := range writers {
		own := fmt.Sprintf("own-%d", w)
		c.ok("CreateLogStream", obj{kLogGroupName: groupA, kLogStreamName: own})

		wg.Go(func() {
			for b := range batches {
				// Each writer goes back in time on every other batch, so the
				// puts merge into the middle of the stream as well as append.
				start := base + float64((b%2)*1000+w)

				events := make([]any, 0, 2*perPut)
				for i := range perPut {
					events = append(events, start+float64(i), fmt.Sprintf("%d-%d-%d", w, b, i))
				}

				c.put(groupA, nameShared, events...)
				c.put(groupA, own, events...)
			}
		})
	}

	wg.Go(func() {
		for range batches {
			var buf bytes.Buffer
			require.NoError(t, p.Snapshot(&buf))
			c.ok("FilterLogEvents", obj{kLogGroupName: groupA, kLimit: 50})
			c.ok("DescribeLogGroups", obj{})
			c.ok("DescribeLogStreams", obj{kLogGroupName: groupA, "orderBy": "LastEventTime"})
		}
	})

	wg.Wait()

	total := writers * batches * perPut
	seen := map[string]bool{}

	for _, name := range []string{nameShared, "own-0", "own-7"} {
		out := c.ok("GetLogEvents", obj{kLogGroupName: groupA, kLogStreamName: name, kStartFromHead: true})
		events := list(t, out, "events")

		if name == nameShared {
			require.Len(t, events, total)
		} else {
			require.Len(t, events, batches*perPut)
		}

		for i := 1; i < len(events); i++ {
			require.LessOrEqual(t, events[i-1][kTimestamp], events[i][kTimestamp], name)
		}
	}

	out := c.ok("FilterLogEvents", obj{kLogGroupName: groupA})
	events := list(t, out, "events")
	require.Len(t, events, 2*total)

	for _, e := range events {
		id, ok := e["eventId"].(string)
		require.True(t, ok)
		require.False(t, seen[id], "eventId %s twice", id)
		seen[id] = true
	}

	// A snapshot taken now restores to the same state.
	var buf bytes.Buffer
	require.NoError(t, p.Snapshot(&buf))

	restored := logs.New()
	require.NoError(t, restored.Restore(bytes.NewReader(buf.Bytes())))
	require.Equal(t, out, newClient(t, restored).ok("FilterLogEvents", obj{kLogGroupName: groupA}))
}
