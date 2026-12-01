package sqs_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// A FIFO queue keeps each deduplication id for five minutes after the message
// is gone. Over the query protocol the id arrives as a slice of the request
// text, so a record that kept that slice held the whole request, the body
// included, for the window: the system bench's FIFO query cells peaked at up to
// 1.2 GiB where the matching json cells stayed under 200 MiB. This test is not
// parallel, so the heap it reads is its own.
func TestFIFODeduplicationKeepsNoRequestText(t *testing.T) {
	const (
		messages  = 32
		bodyBytes = 256 << 10
		// limit is a quarter of the bodies the queue saw: the records of 32 ids
		// are a few KiB, and one request text kept per record is 8 MiB.
		limit = messages * bodyBytes / 4
	)

	q := newStack(t).as(protoQuery)
	queueURL := q.createQueue("retain.fifo", map[string]string{attrFifoQueue: valueTrue})
	body := strings.Repeat("abcdefghijklmnopqrstuvwxyz0123456789", bodyBytes/36+1)[:bodyBytes]
	base := heapInUse()

	for i := range messages {
		q.send(queueURL, body, map[string]any{paramGroupID: "g", paramDedupID: "d" + strconv.Itoa(i)})

		got := q.receive(queueURL, nil)
		require.Len(t, got, 1)

		res := q.call(opDeleteMessage, map[string]any{paramQueueURL: queueURL, paramReceiptHandle: got[0].handle})
		require.True(t, res.ok(), "DeleteMessage: %s %s", res.errorCode(), res.errorMessage())
	}

	retained := heapInUse() - base
	require.Less(t, retained, int64(limit),
		"the queue holds %d bytes after %d messages of %d bytes were deleted", retained, messages, bodyBytes)
}
