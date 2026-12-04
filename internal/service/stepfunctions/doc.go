// Package stepfunctions implements AWS Step Functions: state machines
// created, described, listed, updated and deleted, their published versions,
// the aliases that route to those versions, and tags, and the executions of
// a JSONPath machine. Every definition is checked by package asl before it is
// stored, the way CreateStateMachine and ValidateStateMachineDefinition
// answer. A definition in QueryLanguage JSONata is checked for shape and
// stored as written; an execution of it fails at its start.
//
// StartExecution, StartSyncExecution, DescribeExecution, GetExecutionHistory,
// StopExecution and ListExecutions run on asl's interpreter. A Wait state or a
// retry interval parks the execution on the provider's timer heap, armed on
// demand, so a waiting execution holds no goroutine. An express execution is
// forgotten once it ends, as nothing reads one back. Close aborts every
// running execution and stops the timer heap. ListMapRuns and
// DescribeMapRun read the map runs of a distributed Map, whose ItemReader and
// ResultWriter reach S3 through internal/inproc. DescribeStateMachine and
// DescribeStateMachineForExecution answer the variables each state reads.
// Activities, UpdateMapRun and TestState answer 501 through the generated
// Unimplemented.
//
// A logging configuration that names a CloudWatch Logs group is checked by
// creating the validation log stream in that group through internal/inproc,
// as LocalStack does, so the group must exist. An execution of a machine
// that logs writes its events at the configured level to a stream of its own
// in that group, named "states/" and the execution ARN with each colon made a
// slash, as the Logs service refuses a colon in a stream name.
//
// The behavior follows LocalStack's provider (services/stepfunctions/provider.py
// at 8b9a79f), with AWS's text where a recorded snapshot shows it.
package stepfunctions
