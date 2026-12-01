package sqs_test

import (
	"strings"
	"testing"
)

// BenchmarkReceiveBatchQuery is the system bench's batch receive over the
// query protocol in process: ReceiveMessage of ten messages, each the payload
// shrunk so ten fit a 1 MiB batch, as bench/sqs.go sends them. At 1MiB that is
// ten bodies of 104857 bytes in one response, the shape BenchmarkReceiveMessage
// leaves out. Each body grew the response buffer by a copy of all it held, and
// the allocation of that drove the collections that made the cell slower than
// LocalStack's.
func BenchmarkReceiveBatchQuery(b *testing.B) {
	for _, kind := range []queueKind{queueStandard, queueFIFO} {
		for _, p := range []benchPayload{payload64Ki, payload1MiB} {
			c := cell{proto: protoQueryName, kind: kind, payload: p, max: benchBatch}

			b.Run("queue="+string(kind)+"/payload="+p.name, func(b *testing.B) {
				env := newBenchEnv(b)
				queueURL := env.queue(kind)
				body := benchBody(p.entryBytes())
				env.fillBody(queueURL, kind, benchBatch, body, 0, 1)

				caller := env.caller(protoQueryName, "ReceiveMessage", receiveBody(c, queueURL))
				if answer := caller.probe(); strings.Count(answer, "<MessageId>") != benchBatch {
					b.Fatalf("the answer does not hold %d messages: %.300s", benchBatch, answer)
				}

				b.ReportAllocs()
				b.SetBytes(int64(p.entryBytes() * benchBatch))

				for i := 1; b.Loop(); i++ {
					if i%benchRefillCalls == 0 {
						b.StopTimer()
						env.purge(queueURL)
						env.fillBody(queueURL, kind, benchBatch, body, 0, 1)
						b.StartTimer()
					}

					caller.call()
				}
			})
		}
	}
}
