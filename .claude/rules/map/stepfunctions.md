---
paths:
  - "internal/service/stepfunctions/**"
verified-at: 0bf34eb3ed08051fed3004307c640b597f3062c1
---
# Step Functions
State machines, versions, aliases, tags, executions (JSONPath and JSONata), tasks, activities, TestState.
- Entry points: `{doc,provider,state,machines,versions,aliases,tags,logging,snapshot,executions,tasks,activities,mock,teststate,maprun,redrive,timers}.go`; `asl/{validate,retry-parse,program,run,redrive,states,task,integrations,map,distributed,map-run-update,batch}.go`, `asl/{references,history,events,expr,jsonpath,choice,value,teststate}.go`, `asl/jsonata*.go`, `asl/mockshape*`.
- How it works:
  - A State per account and region holds machines, versions, aliases and executions under `mu`; task tokens and activities under `taskMu`.
  - `asl.Start` runs an execution in continuation style under its own lock, 64 steps a turn. Wait, retry and timeouts park on `timers.go`. A panic or the 25,000th event fails it.
  - RedriveExecution puts a new `asl.Execution` with the same history in `execution.run`, from the `record` a run that did not succeed keeps. 501 for a distributed Map.
  - JSONata: expressions compile with the program, kept in `body.refs`; a `queryScope` binds `$states` and variables for `internal/jsonata`, 1 s each.
  - Task: `asl.parseResource`, then a `serviceTasks` entry: lambda, sqs, dynamodb, sns, states (`.sync` polls every 500 ms), aws-sdk. The provider calls lambda and sqs by `serviceCalls`, the rest by `sdk/` through `internal/protocol/client`. Calls run on a goroutine and re-enter by `turn`. `.waitForTaskToken` and activity tasks wait on an `asl.Callback` that SendTask* find by token.
  - SFN_MOCK_CONFIG (`mock.go`) answers states for `<machine ARN>#<test case>`.
  - Distributed Map uses S3 via `Host.S3`, with a `MapRun` that UpdateMapRun changes in a turn. Ended express runs go.
  - TestState: `asl.RunTestState` runs one state alone with `tsState` hooks (nil elsewhere). `mockshape` checks mocks.
- Touches: wire (`internal/api/stepfunctions`, `internal/protocol/client`, `internal/pyjson`), logs, through inproc lambda, sqs, sns, dynamodb, s3 and any aws-sdk service, config (`SFN_MOCK_CONFIG`), state (`snapshot.go`: activities, not executions).
- Watch out:
  - JSON is as Python writes it: key order, `ensure_ascii`, floats.
  - Lock order: State `mu`, `queries.turn` (JSONata only), execution `mu`, `taskMu` (leaf); never call a Callback holding `taskMu`. `x.mu` is given up while an expression runs.
  - Behavior follows LocalStack 8b9a79f; an AWS snapshot's text wins.
