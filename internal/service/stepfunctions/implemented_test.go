package stepfunctions_test

import (
	"testing"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// Test_implemented holds what GET /_gostack/services reports for Step
// Functions: the 17 operations on state machines, versions, aliases, tags and
// definitions, the 7 on executions, the 2 on map runs, the 5 on activities and
// the 3 task callbacks; redrives, TestState and UpdateMapRun answer 501
// through the generated Unimplemented.
func Test_implemented(t *testing.T) {
	reg := stepfunctions.New(nil).Registration()

	implemented, ok := service.Implemented(reg.Handler, sfnapi.Operations, sfnapi.OperationMethod)
	require.True(t, ok, "the registration must hand GET /_gostack/services its handler")
	require.ElementsMatch(t, []string{
		"CreateStateMachine", "CreateStateMachineAlias", "DeleteStateMachine", "DeleteStateMachineAlias",
		"DeleteStateMachineVersion", "DescribeStateMachine", "DescribeStateMachineAlias", "ListStateMachineAliases",
		"ListStateMachineVersions", "ListStateMachines", "ListTagsForResource", "PublishStateMachineVersion",
		"TagResource", "UntagResource", "UpdateStateMachine", "UpdateStateMachineAlias",
		"ValidateStateMachineDefinition", "StartExecution", "StartSyncExecution", "DescribeExecution",
		"GetExecutionHistory", "StopExecution", "ListExecutions", "DescribeStateMachineForExecution", "ListMapRuns",
		"DescribeMapRun", "CreateActivity", "DeleteActivity", "DescribeActivity", "ListActivities",
		"GetActivityTask", "SendTaskSuccess", "SendTaskFailure", "SendTaskHeartbeat",
	}, implemented)

	for _, operation := range []string{
		"RedriveExecution", "TestState", "UpdateMapRun",
	} {
		require.Contains(t, sfnapi.Operations, operation)
		require.NotContains(t, implemented, operation)
	}
}
