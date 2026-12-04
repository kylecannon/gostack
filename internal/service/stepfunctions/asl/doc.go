// Package asl reads an Amazon States Language definition and checks it the way
// CreateStateMachine and ValidateStateMachineDefinition do before a state
// machine is stored. It checks shape only: the fields a state needs, the
// targets its transitions name, the query language each state is written in,
// the JSONPath and intrinsic function values of a JSONPath state's templates,
// RFC 3339 timestamps, task credentials, the optimized integrations AWS
// recognizes, and what an EXPRESS machine may not use. Nothing here runs a
// state machine.
//
// A JSONata state's expressions are kept as written: their execution, and
// the check of what an expression may reference, come with the interpreter.
//
// The diagnostics carry AWS's codes, texts and locations where a recorded
// AWS snapshot shows them (LocalStack's tests under
// tests/aws/services/stepfunctions). The structural faults no snapshot records,
// a field of the wrong JSON type, a state with both or neither of Next and
// End, a transition to a state that does not exist, are refused with AWS's
// code and a text of this package's. Every definition LocalStack's tests
// create and AWS accepts passes. Unknown fields, unreachable states and
// anything else AWS checks beyond these are not checked.
package asl
