---
paths:
  - "internal/service/stepfunctions/**"
verified-at: 67d40abdab03a02811dca2deafb4f26e6f8ec6b8
---
# Step Functions
State machine definitions: create, validate, update, versions, aliases and tags. No executions yet.
- Entry points: `stepfunctions/doc.go`, `provider.go` (`Registration`, the mutating set, ARN checks, paging), `state.go`, `machines.go`, `versions.go`, `aliases.go`, `tags.go`, `logging.go`, `snapshot.go`; `asl/validate.go`, `asl/intrinsic.go`, `asl/label.go`.
- How it works:
  - 17 operations. Executions, activities, map runs and TestState answer 501 through the generated `Unimplemented`.
  - A State per account and region holds machines, versions and aliases by ARN under one lock. CreateStateMachine drops it to check the log group and definition, UpdateStateMachine to check the definition; each looks the machine up again under it.
  - A machine and each version embed `body` (definition, role, type, logging, tracing, encryption, revision id). UpdateStateMachine starts a new revision when the definition (compared as JSON), role, logging or tracing changes. `Published` maps a revision to its version, so a second publish of one revision answers the same version. Version numbers are never reused.
  - `asl.Validate` parses the definition and returns AWS's diagnostics: invalid JSON in Jackson's words, required fields, Next/End, transition targets, state types, QueryLanguage, JSONPath and intrinsic templates, Wait timestamps, Task resources and credentials, EXPRESS limits, then a Map `Label` fault in LocalStack's `Error=ValueError` text. JSONata expressions are kept, never evaluated. CreateStateMachine and UpdateStateMachine refuse with `InvalidDefinition`; ValidateStateMachineDefinition answers the list.
  - A logging configuration's log group is checked by creating LocalStack's validation stream in it through `internal/inproc`. With Logs unbound or not enabled, the check passes.
- Touches: wire (`internal/api/stepfunctions`, json 1.0), logs (inproc CreateLogStream), state (`snapshot.go`, `{"v":1}` envelope).
- Watch out:
  - An alias routes only to versions of its own machine. Restore checks every ARN against its name and place and every version against its machine before it replaces anything; an alias routing elsewhere is dropped, not fatal.
  - Behavior follows LocalStack 8b9a79f (`services/stepfunctions/provider.py`); where an AWS snapshot exists, its text wins.
