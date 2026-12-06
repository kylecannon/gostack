---
paths:
  - "internal/service/lambda/**"
  - "internal/container/**"
verified-at: 3c6eadce52b1212abaa732b3c57c29c90e88cc82
---
# Lambda
Functions, versions, aliases, tags, Invoke in Docker, mappings (SQS, DynamoDB Streams), async invocation, URLs, layers, concurrency, policies, code signing.
- Entry points: `lambda/provider.go` (`Registration`, mutating set, Reset, Close order), `functions.go`, `update.go`, `versions.go`, `aliases.go`, `code.go`, `transition.go`, `state.go`, `snapshot.go`; Invoke: `invoke.go`, `runtime.go`, `start.go`, `callbacks.go`, `docker-flags.go`; async: `async.go`, `invoke-config.go`, `destinations.go`; mappings: `mappings.go`, `pollers.go`, `source-queue.go`, `source-stream.go`; URLs: `urls.go`, `url-invoke.go`; `layers.go`, `code-signing.go`, `function-settings.go`, `concurrency.go`, `provisioned.go`, `permissions.go`, `internal/container/docker.go`.
- How it works:
  - 66 operations (`Test_implemented`); the rest answer 501. A URL's host is claimed by the gateway (`ROUTING_REACH`).
  - Invoke runs `public.ecr.aws/lambda/<runtime>` with lambda-runtime-init, layers to /opt and code copied in; idle containers wait on a timer. A changed RevisionID retires warm containers.
  - An Event invoke is an `asyncEvent` on `envs.goTracked`; retries wait on `later`. A finished one sends LocalStack's record to SQS, SNS or a function and, when it failed, the DLQ.
  - A mapping's poller runs only while it is enabled and after `bound`; SQS deletes what the batch did not fail, Streams read through inproc GetRecords.
  - State per account and region: functions (versions, aliases, configs, policies, URLs, provisioned), mappings, layers, code signing configs.
  - The snapshot (`{"v":1}`; `snapshot-v1.json` frozen, `snapshot-v1-extras.json` holds every later key) names blobs by id; a layer blob lives while any State names it (`blobsOf`).
- Touches: wire, state (`UseBlobs`), s3 (GetObject; notifications invoke), messaging (SQS, SNS), dynamodb (streams), parity.
- Watch out:
  - Lock order: `transfer`, `State.mu`, then `pollers.mu` or `leases.mu`. Close: pollers, `later`, timers, envs.
  - `run` takes a lease (`leases.go`) or answers 429; a throttled Event retries each 1 s. Policies are never enforced.
  - An Event invoke's version is picked once; each try reads its invoke config; it is dropped when `asyncEvent.fn` is gone.
  - Settings: `cmd/gostack/settings-lambda.go` (`RetryBaseDelay`, `DockerFlags`, `Host`). An Event invoke keeps the caller's trace as LocalStack queues it (`trace.queued`).
