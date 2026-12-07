---
paths:
  - "internal/service/stepfunctions/**"
verified-at: 3716dec84d0b97e84c8819b28733c3449a4caab7
---
# Step Functions
State machine definitions (create, validate, update, versions, aliases, tags) and JSONPath executions.
- Entry points: `doc.go`, `provider.go`, `state.go`, `machines.go`, `versions.go`, `aliases.go`, `tags.go`, `logging.go`, `snapshot.go`, `executions.go`, `maprun.go`, `execution-log.go`, `timers.go`, `shutdown.go`; `asl/validate.go`, `asl/retry-parse.go`, `asl/program.go`, `asl/run.go`, `asl/states.go`, `asl/map.go`, `asl/distributed.go`, `asl/references.go`, `asl/history.go`, `asl/expr.go`, `asl/jsonpath.go`, `asl/choice.go`, `asl/value.go`.
- How it works:
  - A State per account and region holds machines, versions, aliases and executions by ARN under one lock. Activities, UpdateMapRun and TestState answer 501.
  - A machine and each version embed `body`; UpdateStateMachine starts a new revision when definition, role, logging or tracing changes. Version numbers are never reused.
  - `asl.Validate` returns AWS's diagnostics; CreateStateMachine and UpdateStateMachine refuse with `InvalidDefinition`.
  - `asl.ParseProgram` + `asl.Start` run an execution in continuation style under its own lock, 64 steps a turn. Wait, retry and timeout park through `Host.After` on `timers.go`'s heap (one AfterFunc, armed on demand). `contain` turns a panic, and the 25,000th event, into a States.Runtime failure. Close aborts runs.
  - History follows LocalStack's events and previous ids. Task calls no integration (States.Runtime); JSONata fails.
  - Distributed Map: items from S3 via `Host.S3` (inproc), muted item history, a `MapRun` record (ListMapRuns, DescribeMapRun), ResultWriter manifest.
  - Express runs are dropped when they end; Describe and History refuse an express ARN.
  - Logging: validation stream at create; per execution a stream `states/<arn with : as />` through `internal/inproc`.
- Touches: wire (`internal/api/stepfunctions`, json 1.0), logs and s3 (inproc), state (`snapshot.go`, `{"v":1}`; executions not persisted).
- Watch out:
  - Values are JSON as Python writes it: key order kept, `ensure_ascii`, Python float repr. `extract_json` unwraps only a trailing `[n]`.
  - Restore checks every ARN before it replaces anything.
  - Lock order: State, then execution; Stop only after releasing the State's lock.
  - Behavior follows LocalStack 8b9a79f (`services/stepfunctions/`); where an AWS snapshot exists, its text wins.
