// Package asl reads an Amazon States Language definition, checks it the way
// CreateStateMachine and ValidateStateMachineDefinition do before a state
// machine is stored, and runs a JSONPath one.
//
// Validate checks shape only: the fields a state needs, the targets its
// transitions name, the query language each state is written in, the
// JSONPath and intrinsic function values of a JSONPath state's templates,
// RFC 3339 timestamps, task credentials, the optimized integrations AWS
// recognizes, and what an EXPRESS machine may not use. A JSONata state's
// expressions are kept as written and never evaluated.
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
// items and writes its ResultWriter manifest through Host.S3. A program with
// a JSONata state fails at its start. VariableReferences is the static
// analysis DescribeStateMachine answers.
//
// RunTestState runs one state of a program on the same interpreter, as
// TestState does: a program of that state alone, with hooks (teststate.go)
// that record what each stage produced, answer a mock in place of the state's
// work, and end the run where the state hands over. A JSONata state that holds
// no expression runs there, taking its Arguments and Output as written.
// mockshape checks a mocked result against the output shape of the API its
// integration calls.
//
// An execution runs in continuation style under its own lock, a bounded
// number of steps per turn. Where it has to wait, a Wait state, a retry
// interval or a timeout, it registers with Host.After and returns, and the
// host's timer resumes it. Stop wakes every parked branch. A panic inside a
// step fails the execution with States.Runtime rather than the process.
// Values are JSON as Python reads and writes it: objects keep their key order
// and output is written with ensure_ascii, as LocalStack's history shows it.
package asl
