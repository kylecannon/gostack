---
paths:
  - "internal/service/stepfunctions/**"
verified-at: 8e5294b8ed696970a3a1ab3815e4f1c836a07ced
---
# Step Functions
State machine definitions (create, validate, update, versions, aliases, tags) and JSONPath executions.
- Entry points: `doc.go`, `provider.go`, `state.go`, `machines.go`, `versions.go`, `aliases.go`, `tags.go`, `logging.go`, `snapshot.go`, `executions.go`, `maprun.go`, `execution-log.go`, `timers.go`; `asl/validate.go`, `asl/program.go`, `asl/run.go`, `asl/states.go`, `asl/map.go`, `asl/distributed.go`, `asl/references.go`, `asl/history.go`, `asl/expr.go`, `asl/jsonpath.go`, `asl/choice.go`, `asl/value.go`.
- How it works:
  - A State per account and region holds machines, versions, aliases and executions by ARN under one lock. Activities, UpdateMapRun and TestState answer 501.
  - A machine and each version embed `body`; UpdateStateMachine starts a new revision when definition, role, logging or tracing changes. Version numbers are never reused.
  - `asl.Validate` returns AWS's diagnostics; CreateStateMachine and UpdateStateMachine refuse with `InvalidDefinition`.
  - `asl.ParseProgram` + `asl.Start` run an execution in continuation style under its own lock, 64 steps a turn. Wait, retry and timeout park through `Host.After` on `timers.go`'s heap (one AfterFunc, armed on demand). `contain` turns a panic into a States.Runtime failure.
  - History follows LocalStack's events and previous ids. Task calls no integration (States.Runtime); JSONata fails.
  - Distributed Map: items from S3 via `Host.S3` (inproc), muted item history, a `MapRun` record (ListMapRuns, DescribeMapRun), ResultWriter manifest.
  - Express executions run sync and are dropped when they end; an express ARN is refused by Describe and History.
  - Logging: validation stream at create; per execution a stream `states/<arn with : as />` through `internal/inproc`.
- Touches: wire (`internal/api/stepfunctions`, json 1.0), logs and s3 (inproc), state (`snapshot.go`, `{"v":1}`; executions not persisted).
- Watch out:
  - Values are JSON as Python writes it: key order kept, `ensure_ascii`, Python float repr. `extract_json` unwraps only a trailing `[n]`.
  - Restore checks every ARN before it replaces anything.
  - Behavior follows LocalStack 8b9a79f (`services/stepfunctions/`); where an AWS snapshot exists, its text wins.
