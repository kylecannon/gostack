---
paths:
  - "internal/service/stepfunctions/**"
verified-at: 3bf033164d6c9585c1068ec6a3420090de7d4b1b
---
# Step Functions
State machine definitions (create, validate, update, versions, aliases, tags), JSONPath executions, Task integrations, task tokens, activities.
- Entry points: `doc.go`, `provider.go`, `state.go`, `machines.go`, `versions.go`, `aliases.go`, `tags.go`, `logging.go`, `snapshot.go`, `executions.go`, `tasks.go`, `activities.go`, `mock.go`, `maprun.go`, `execution-log.go`, `timers.go`, `shutdown.go`; `asl/validate.go`, `asl/retry-parse.go`, `asl/program.go`, `asl/run.go`, `asl/states.go`, `asl/task.go`, `asl/integrations.go`, `asl/map.go`, `asl/distributed.go`, `asl/references.go`, `asl/history.go`, `asl/expr.go`, `asl/jsonpath.go`, `asl/choice.go`, `asl/value.go`.
- How it works:
  - A State per account and region holds machines, versions, aliases and executions under `mu`; task tokens and activities under `taskMu`. UpdateMapRun, RedriveExecution and TestState answer 501.
  - `asl.Validate` returns AWS's diagnostics (`InvalidDefinition`).
  - `asl.Start` runs an execution in continuation style under its own lock, 64 steps a turn. Wait, retry and timeouts park on `timers.go`'s heap. A panic, or the 25,000th event, is States.Runtime.
  - Task: `asl.parseResource`, then a `serviceTasks` entry (asl): lambda, sqs, dynamodb, sns, states (`.sync` polls every 500 ms), aws-sdk. The provider calls lambda and sqs by `serviceCalls`, the rest by `sdk/` through `internal/protocol/client`. Calls run through `internal/inproc` on a goroutine and re-enter by `turn`. `.waitForTaskToken` and activity tasks wait on an `asl.Callback`; SendTask* find it by token.
  - GetActivityTask long-polls 60 s on the activity's wake channel. SFN_MOCK_CONFIG (`mock.go`) answers states for `<machine ARN>#<test case>`.
  - Distributed Map reads and writes S3 via `Host.S3`, with a `MapRun` record.
  - Express runs are dropped when they end, with their tokens.
- Touches: wire (`internal/api/stepfunctions`, `internal/protocol/client`, `internal/pyjson`), logs, and through inproc lambda, sqs, sns, dynamodb, s3 and any aws-sdk service, config (`SFN_MOCK_CONFIG`), state (`snapshot.go`; activities persisted, executions not).
- Watch out:
  - Values are JSON as Python writes it: key order kept, `ensure_ascii`, Python float repr.
  - Lock order: State `mu`, then execution, then `taskMu` (leaf); never call a Callback holding `taskMu`.
  - Behavior follows LocalStack 8b9a79f (`services/stepfunctions/`); an AWS snapshot's text wins.
