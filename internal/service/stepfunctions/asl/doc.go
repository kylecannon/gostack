// Package asl reads an Amazon States Language definition, checks it the way
// CreateStateMachine and ValidateStateMachineDefinition do before a state
// machine is stored, and runs it, in JSONPath, in JSONata or in both.
//
// Validate checks shape only: the fields a state needs, the targets its
// transitions name, the query language each state is written in, the
// JSONPath and intrinsic function values of a JSONPath state's templates,
// RFC 3339 timestamps, task credentials, the optimized integrations AWS
// recognizes, and what an EXPRESS machine may not use. A JSONata state's
// expressions are not read: one that does not parse fails the state that
// evaluates it.
//
// The diagnostics carry AWS's codes, texts and locations where a recorded
// AWS snapshot shows them (LocalStack's tests under
// tests/aws/services/stepfunctions). The structural faults no snapshot records,
// a field of the wrong JSON type, a state with both or neither of Next and
// End, a transition to a state that does not exist, are refused with AWS's
// code and a text of this package's. Every definition LocalStack's tests
// create and AWS accepts passes. Unknown fields, unreachable states and
// anything else AWS checks beyond these are not checked.
//
// ParseProgram turns a definition into a Program; Start and StartSync run it.
// The interpreter runs Pass, Task, Choice, Wait, Succeed, Fail, Parallel and
// Map states with InputPath, Parameters, ResultSelector, ResultPath,
// OutputPath, the States.* intrinsics, variables, Retry and Catch, and keeps
// the history LocalStack records, event for event and with its previous
// event ids. A Task state calls no integration: it fails with States.Runtime,
// which its Retry and Catch see. A distributed Map reads its items through
// Host.S3, keeps a MapRun with LocalStack's counts, records no events for its
// items and writes its ResultWriter manifest through Host.S3.
// Execution.UpdateMapRun changes the concurrency and the tolerated failures of
// a map run that is still going, in a turn of its execution.
// VariableReferences is the static analysis DescribeStateMachine answers.
//
// The fields of a JSONata state that take an expression are compiled into
// queryTemplates with the program (jsonata-compile.go) and evaluated by a
// queryScope (jsonata.go), which hands $states and the variables an
// expression names to internal/jsonata as bindings. An expression runs for at
// most a second, without the execution's lock and with the execution's
// context, which a stop cancels. One that fails, or gives a value its field
// cannot take, fails the state with States.QueryEvaluationError and an
// EvaluationFailed event.
//
// RunTestState runs one state of a program on the same interpreter, as
// TestState does: a program of that state alone, with hooks (teststate.go)
// that record what each stage produced, answer a mock in place of the state's
// work, and end the run where the state hands over. mockshape checks a mocked
// result against the output shape of the API its integration calls.
//
// Execution.Redrive goes on with an execution that failed, timed out or was
// stopped, in a new Execution that takes over the history (redrive.go). For
// that a run keeps, when it ends, a record of each frame that had not finished,
// which names the events that hold its values as text. The children of a
// distributed Map have none, so their records and results are text of their own
// (map-run-redrive.go).
//
// An execution runs in continuation style under its own lock, a bounded
// number of steps per turn. One with JSONata states also holds a turn lock for
// the whole turn, taken before its own. Where it has to wait, a Wait state, a retry
// interval or a timeout, it registers with Host.After and returns, and the
// host's timer resumes it. Stop wakes every parked branch. A panic inside a
// step fails the execution with States.Runtime rather than the process.
// Values are JSON as Python reads and writes it: objects keep their key order
// and output is written with ensure_ascii, as LocalStack's history shows it.
package asl
