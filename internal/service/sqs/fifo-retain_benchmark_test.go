package sqs_test

import (
	"runtime"
	"testing"

	sqsapi "github.com/kylecannon/gostack/internal/api/sqs"
)

// BenchmarkFIFORetained is the system bench's fifo/single/query cycle in
// process: SendMessage over the query protocol to a FIFO queue, then the
// message received and deleted. It reports the heap still in use per message
// once every message is gone, which is what the deduplication window holds.
// A record that kept a slice of its request held the whole request text, the
// body included, for the five minutes.
func BenchmarkFIFORetained(b *testing.B) {
	for _, p := range []benchPayload{payload256B, payload64Ki} {
		b.Run("proto=query/queue=fifo/payload="+p.name, func(b *testing.B) {
			env := newBenchEnv(b)
			queueURL := env.queue(queueFIFO)
			body := sendBody(cell{proto: protoQueryName, kind: queueFIFO, payload: p}, queueURL)
			caller := env.caller(protoQueryName, opSend, body)
			base := heapInUse()

			b.ReportAllocs()
			b.SetBytes(int64(p.bytes))

			for i := 0; b.Loop(); i++ {
				dedupe(body, i)
				caller.call()

				handle := env.handles(queueURL, 1)[0]

				_, err := env.provider.DeleteMessage(env.ctx, &sqsapi.DeleteMessageInput{
					QueueUrl: &queueURL, ReceiptHandle: &handle,
				})
				if err != nil {
					b.Fatal(err)
				}
			}

			b.StopTimer()
			b.ReportMetric(float64(heapInUse()-base)/float64(b.N), "retained-B/op")
		})
	}
}

// heapInUse is the live heap after a collection.
func heapInUse() int64 {
	runtime.GC() //nolint:revive // what is live is measured after a collection

	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)

	return int64(stats.HeapAlloc)
}
