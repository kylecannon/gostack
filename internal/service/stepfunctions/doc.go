// Package stepfunctions implements AWS Step Functions: state machines
// created, described, listed, updated and deleted, their published versions,
// the aliases that route to those versions, and tags, and the executions of
// a machine in JSONPath or JSONata. Every definition is checked by package asl
// before it is stored, the way CreateStateMachine and
// ValidateStateMachineDefinition answer. The program of a machine with JSONata
// states is kept with its definition, so that its expressions are compiled
// once.
//
// StartExecution, StartSyncExecution, DescribeExecution, GetExecutionHistory,
// StopExecution and ListExecutions run on asl's interpreter. A Wait state or a
// retry interval parks the execution on the provider's timer heap, armed on
// demand, so a waiting execution holds no goroutine. An express execution is
// forgotten once it ends, as nothing reads one back. GetExecutionHistory pages
// when a request names a page size, and answers every event when it names none,
// as LocalStack does. Close aborts every running execution and stops the timer
// heap. ListMapRuns and DescribeMapRun read the map runs of a distributed Map,
// whose ItemReader and ResultWriter reach S3 through internal/inproc, and
// UpdateMapRun changes the concurrency and tolerated failures of one that is
// still going, in a turn of its execution. A map run's child executions are
// counted and not kept, so ListExecutions refuses a map run with a 501.
// DescribeStateMachine and DescribeStateMachineForExecution answer the
// variables each state reads. TestState runs one state on the same
// interpreter, in a program of that state alone (asl.RunTestState).
//
// RedriveExecution goes on with a STANDARD execution that failed, timed out or
// was stopped, in a new asl.Execution that takes the place of the one that ended
// (redrive.go). A distributed Map goes on under the ARN of its map run, whose
// child executions that did not succeed run again.
//
// A Task state calls Lambda's Invoke (arn:aws:states:::lambda:invoke or a
// bare function ARN) or SQS's SendMessage through internal/inproc; each
// integration is one entry in asl's serviceTasks and one in serviceCalls
// here. A .waitForTaskToken task, and a task of an activity, waits for
// SendTaskSuccess or SendTaskFailure on its task token, and times out without
// SendTaskHeartbeat within its HeartbeatSeconds. GetActivityTask waits up to
// 60 seconds for a task of its activity. SFN_MOCK_CONFIG names a file of
// LocalStack's mocked responses, which a machine ARN ending in #<test case>
// runs with in place of the calls.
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
