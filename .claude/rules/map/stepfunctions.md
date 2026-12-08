---
paths:
  - "internal/service/stepfunctions/**"
verified-at: 55b7a2c4e351f157e0e8cb67711b663e207e4b99
---
# Step Functions
State machine definitions (create, validate, update, versions, aliases, tags), JSONPath executions, Task integrations, task tokens, activities, TestState.
- Entry points: `doc.go`, `provider.go`, `state.go`, `machines.go`, `{versions,aliases,tags,logging}.go`, `snapshot.go`, `executions.go`, `tasks.go`, `activities.go`, `mock.go`, `teststate.go`, `maprun.go`, `timers.go`; `asl/{validate,retry-parse,program,run,states,task,integrations,map,distributed}.go`, `asl/{references,history,expr,jsonpath,choice,value}.go`, `asl/teststate.go`, `asl/mockshape*`.
- How it works:
  - A State per account and region holds machines, versions, aliases and executions under `mu`; task tokens and activities under `taskMu`. UpdateMapRun and RedriveExecution answer 501.
  - `asl.Validate` returns AWS's diagnostics.
  - `asl.Start` runs an execution in continuation style under its own lock, 64 steps a turn. Wait, retry and timeouts park on `timers.go`. A panic or the 25,000th event is States.Runtime.
  - Task: `asl.parseResource`, then a `serviceTasks` entry (asl): lambda, sqs, dynamodb, sns, states (`.sync` polls every 500 ms), aws-sdk. The provider calls lambda and sqs by `serviceCalls`, the rest by `sdk/` through `internal/protocol/client`. Calls run through `internal/inproc` on a goroutine, re-entering by `turn`. `.waitForTaskToken` and activity tasks wait on an `asl.Callback` that SendTask* find by token.
  - GetActivityTask long-polls 60 s. SFN_MOCK_CONFIG (`mock.go`) answers states for `<machine ARN>#<test case>`.
  - Distributed Map reads and writes S3 via `Host.S3`, with a `MapRun`. Express runs are dropped when they end, with their tokens.
  - TestState: `asl.RunTestState` runs one state in a program of its own; `tsState` hooks (nil elsewhere) record stages, answer mocks and end the run at the handover. It registers no task token. `mockshape` (generated) checks mocks.
- Touches: wire (`internal/api/stepfunctions`, `internal/protocol/client`, `internal/pyjson`), logs, and through inproc lambda, sqs, sns, dynamodb, s3 and any aws-sdk service, config (`SFN_MOCK_CONFIG`), state (`snapshot.go`: activities, not executions).
- Watch out:
  - Values are JSON as Python writes it: key order, `ensure_ascii`, float repr.
  - Lock order: State `mu`, then execution, then `taskMu` (leaf); never call a Callback holding `taskMu`.
  - Behavior follows LocalStack 8b9a79f; an AWS snapshot's text wins.
