// Package stepfunctions implements the definition side of AWS Step Functions:
// state machines created, described, listed, updated and deleted, their
// published versions, the aliases that route to those versions, and tags.
// Every definition is checked by package asl before it is stored, the way
// CreateStateMachine and ValidateStateMachineDefinition answer. A definition
// in QueryLanguage JSONata is checked for shape and stored as written.
//
// Executions, activities, map runs and TestState answer 501 through the
// generated Unimplemented: nothing runs a state machine yet.
//
// A logging configuration that names a CloudWatch Logs group is checked by
// creating the validation log stream in that group through internal/inproc,
// as LocalStack does, so the group must exist.
//
// The behavior follows LocalStack's provider (services/stepfunctions/provider.py
// at 8b9a79f), with AWS's text where a recorded snapshot shows it.
package stepfunctions
