---
paths:
  - "internal/service/sqs/**"
  - "internal/service/sns/**"
verified-at: 8d70e41abb08abd41e7c64539b4292cc89fff5c5
---
# SQS and SNS
SQS queues, messages and move tasks; SNS topics, subscriptions, publishing and delivery.
- Entry points: `sqs/doc.go` (design), `sqs/provider.go`, `sqs/state.go`, `sqs/standard-contents.go`, `sqs/fifo-contents.go`; `sns/provider.go`, `sns/publish.go`, `sns/deliver.go`, `sns/lanes.go`.
- How it works:
  - **SQS state:** one State per account and region (`store.Bundle`). `State.mu` guards only the queue maps, and each Queue has its own lock, so different queues never wait on each other.
  - **Standard queues:** visible messages sit in a heap. Delayed and in-flight messages sit in a deadline heap with one `time.Timer` for the earliest deadline (`wake-timer.go`, `entry-heap.go`).
  - **Long poll:** waits on a Wake channel with the queue lock released.
  - **Retention:** checked lazily when a queue is read, not on a timer.
  - **FIFO:** `fifo-contents.go` and `fifo-groups.go`. Dedup records share the queue's one deadline heap and timer.
  - **Redrive and move tasks:** `redrive.go` and `move-tasks.go`.
  - **SNS to SQS:** an in-process `AmazonSQS.SendMessage` call through the gateway (`sns/deliver.go`). Other targets: HTTP (`http-delivery.go`), platform endpoints (`device-delivery.go`) and email, as SES calls (`email-delivery.go`).
  - **SNS lanes:** one per destination, delivering in publish order. Envelopes are built and signed in `sns/envelope/`, and filter policies are in `sns/filter/`. FIFO topics are in `sns/fifo.go`.
  - **Persistence:** `snapshot.go` in each package. The `changed(name)` callback reports changes made outside a call.
- Touches: `internal/inproc`, `internal/store`, the generated `internal/api/{sqs,sns}`, `internal/protocol/query`; S3 notifications deliver here.
- Watch out:
  - SQS settings are read on every call, never cached, because the parity config bridge changes `SQS_ENDPOINT_STRATEGY` at runtime.
  - Work on a message body that needs no queue state (the character check, the MD5) runs in `sendRequest.prepare` before `q.mu` is taken. Under the lock a 1 MiB send holds up every other call on the queue, DeleteMessage included.
  - Keep the State lock and a queue's lock separate: `replace()` stops queues only after releasing the State lock.
  - An SNS lane is unbounded and has no goroutine, so memory grows while a destination is slow.
  - SNS follows LocalStack's own provider, not moto. Its sequence number starts at LocalStack's `(now+100)<<33`.
