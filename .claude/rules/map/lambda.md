---
paths:
  - "internal/service/lambda/**"
  - "internal/container/**"
verified-at: f9a644ea501f0983ea154adb641f66456f4a8952
---
# Lambda
Functions, versions, aliases, tags, Invoke in Docker, event source mappings (SQS, DynamoDB Streams), async invocation with destinations, reserved concurrency and resource policies.
- Entry points: `lambda/provider.go` (`Registration`, mutating set, Reset, Close order), `functions.go`, `update.go`, `versions.go`, `aliases.go`, `code.go`, `transition.go`, `state.go`, `snapshot.go`; Invoke: `invoke.go`, `runtime.go`, `start.go`, `callbacks.go`, `docker-flags.go`; async: `async.go`, `invoke-config.go`, `destinations.go`; mappings: `mappings.go`, `pollers.go`, `source-queue.go`, `source-stream.go`; `concurrency.go`, `permissions.go`, `internal/container/docker.go`, `spec.go`.
- How it works:
  - 34 operations (`Test_implemented`); the rest answer 501.
  - Invoke runs `public.ecr.aws/lambda/<runtime>` with lambda-runtime-init copied in; idle containers wait on a timer. A version whose RevisionID changed retires its warm container.
  - An Event invoke is an `asyncEvent` on `envs.goTracked`; retries wait on `later`. A finished one sends LocalStack's record to SQS, SNS or a function and, when it failed, the DLQ.
  - A mapping's poller runs only while it is enabled and after `bound`; SQS deletes what the batch did not fail, Streams read through inproc GetRecords.
  - State per account and region; each function holds `$LATEST`, versions, aliases, invoke configs, reservation and policies.
  - The snapshot (`{"v":1}`; `snapshot-v1.json` frozen, `snapshot-v1-extras.json` holds every later key) names code blobs by id.
- Touches: wire (`internal/api/lambda`), state (`UseBlobs`), s3 (GetObject; S3 notifications invoke with Event), messaging (SQS, SNS), dynamodb (streams), parity (`lambda_`).
- Watch out:
  - Lock order: `transfer`, then `State.mu`, then `pollers.mu`. Close: pollers, `later`, timers, envs.
  - Policies and reserved concurrency are kept and answered, never enforced on invoke.
  - Async config is looked up by the invoked qualifier, as AWS documents.
  - Settings: `cmd/gostack/settings-lambda.go` (`RetryBaseDelay`, `DockerFlags`, `Host`). An Event invoke keeps the caller's trace as LocalStack queues it (`trace.queued`).
