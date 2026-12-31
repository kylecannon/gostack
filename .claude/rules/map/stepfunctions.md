---
paths:
  - "internal/service/stepfunctions/**"
verified-at: 882c677bef9057f723f4dc401056a47d49f19a04
---
# Step Functions
State machines, versions, aliases, tags, executions (JSONPath and JSONata), Task integrations, task tokens, activities, TestState.
- Entry points: `{doc,provider,state,machines,versions,aliases,tags,logging,snapshot,executions,tasks,activities,mock,teststate,maprun,timers}.go`; `asl/{validate,retry-parse,program,run,states,task,integrations,map,distributed,map-run-update,batch}.go`, `asl/{references,history,events,expr,jsonpath,choice,value,teststate}.go`, `asl/jsonata*.go`, `asl/mockshape*`.
- How it works:
  - A State per account and region holds machines, versions, aliases and executions under `mu`; task tokens and activities under `taskMu`. RedriveExecution answers 501.
  - `asl.Start` runs an execution in continuation style under its own lock, 64 steps a turn. Wait, retry and timeouts park on `timers.go`. A panic or the 25,000th event is States.Runtime.
  - JSONata: expressions compile with the program, kept in `body.refs`; a `queryScope` binds `$states` and variables for `internal/jsonata`, 1 s each.
  - Task: `asl.parseResource`, then a `serviceTasks` entry: lambda, sqs, dynamodb, sns, states (`.sync` polls every 500 ms), aws-sdk. The provider calls lambda and sqs by `serviceCalls`, the rest by `sdk/` through `internal/protocol/client`. Calls run through `internal/inproc` on a goroutine, re-entering by `turn`. `.waitForTaskToken` and activity tasks wait on an `asl.Callback` that SendTask* find by token.
  - GetActivityTask long-polls 60 s. SFN_MOCK_CONFIG (`mock.go`) answers states for `<machine ARN>#<test case>`.
  - Distributed Map uses S3 via `Host.S3`, with a `MapRun` that UpdateMapRun changes in a turn. Ended express runs are dropped.
  - TestState: `asl.RunTestState` runs one state alone; `tsState` hooks (nil elsewhere) record stages, answer mocks and end the run at the handover. `mockshape` checks mocks.
- Touches: wire (`internal/api/stepfunctions`, `internal/protocol/client`, `internal/pyjson`), logs, through inproc lambda, sqs, sns, dynamodb, s3 and any aws-sdk service, config (`SFN_MOCK_CONFIG`), state (`snapshot.go`: activities, not executions).
- Watch out:
  - JSON is as Python writes it: key order, `ensure_ascii`, float repr.
  - Lock order: State `mu`, `queries.turn` (JSONata only), execution `mu`, `taskMu` (leaf); never call a Callback holding `taskMu`. `x.mu` is given up while an expression runs.
  - Behavior follows LocalStack 8b9a79f; an AWS snapshot's text wins.
