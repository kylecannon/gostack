---
paths:
  - "internal/service/stepfunctions/**"
verified-at: 75255ca84f137f929398553ab00380d783ace883
---
# Step Functions
State machine definitions (create, validate, update, versions, aliases, tags), JSONPath executions, Task integrations, task tokens, activities, TestState.
- Entry points: `doc.go`, `provider.go`, `state.go`, `machines.go`, `versions.go`, `aliases.go`, `tags.go`, `logging.go`, `snapshot.go`, `executions.go`, `tasks.go`, `activities.go`, `mock.go`, `teststate.go`, `maprun.go`, `timers.go`; `asl/validate.go`, `asl/retry-parse.go`, `asl/program.go`, `asl/run.go`, `asl/states.go`, `asl/task.go`, `asl/integrations.go`, `asl/map.go`, `asl/distributed.go`, `asl/references.go`, `asl/history.go`, `asl/expr.go`, `asl/jsonpath.go`, `asl/choice.go`, `asl/value.go`, `asl/teststate.go`, `asl/mockshape*`.
- How it works:
  - A State per account and region holds machines, versions, aliases and executions under `mu`; task tokens and activities under `taskMu`. UpdateMapRun and RedriveExecution answer 501.
  - `asl.Validate` returns AWS's diagnostics.
  - `asl.Start` runs an execution in continuation style under its own lock, 64 steps a turn. Wait, retry and timeouts park on `timers.go`'s heap. A panic or the 25,000th event is States.Runtime.
  - Task: `asl.parseResource`, then one `serviceTasks` entry (asl) plus one `serviceCalls` entry (provider) per integration; built: lambda:invoke, sqs:sendMessage. Calls go through `internal/inproc` on a goroutine and re-enter by `turn`. `.waitForTaskToken` and activity tasks wait on an `asl.Callback`; SendTask* find it by token.
  - GetActivityTask long-polls 60 s. SFN_MOCK_CONFIG (`mock.go`) answers states for `<machine ARN>#<test case>`.
  - Distributed Map reads and writes S3 via `Host.S3`, with a `MapRun`. Express runs are dropped when they end, with their tokens.
  - TestState: `asl.RunTestState` runs one state in a program of its own; `tsState` hooks (nil elsewhere) record stages, answer mocks and end the run at the handover. It registers no task token. `mockshape` (generated) checks mocks.
- Touches: wire (`internal/api/stepfunctions`), logs, s3, lambda and sqs (inproc), config (`SFN_MOCK_CONFIG`), state (`snapshot.go`; activities persisted, executions not).
- Watch out:
  - Values are JSON as Python writes it: key order kept, `ensure_ascii`, Python float repr.
  - Lock order: State `mu`, then execution, then `taskMu` (leaf); never call a Callback holding `taskMu`.
  - Behavior follows LocalStack 8b9a79f (`services/stepfunctions/`); an AWS snapshot's text wins.
