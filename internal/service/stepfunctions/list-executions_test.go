package stepfunctions_test

import (
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
)

const (
	kRedriveFilter = "redriveFilter"
	pendingRedrive = "PENDING_REDRIVE"
	redriven       = "REDRIVEN"
)

// TestListExecutionsFilters lists the executions of a machine and of a map run
// with the filters each takes: a machine's take a status and nothing of
// redrives, and a map run's child executions are not kept, so they are never
// listed as none.
func TestListExecutionsFilters(t *testing.T) {
	const (
		one      = "1 validation error detected: "
		two      = "2 validation errors detected: "
		status   = "' at 'statusFilter' failed to satisfy constraint: Member must satisfy enum value set: "
		statuses = "[SUCCEEDED, TIMED_OUT, PENDING_REDRIVE, ABORTED, FAILED, RUNNING]"
		redrive  = "' at 'redriveFilter' failed to satisfy constraint: Member must satisfy enum value set: " +
			"[REDRIVEN, NOT_REDRIVEN]"
		onlyRedrive = "redriveFilter can be used only with a mapRunArn"
		onlyPending = "statusFilter PENDING_REDRIVE can be used only with a mapRunArn"
		unknown     = mapRunPrefix + "m/label:0f8fad5b-d9cb-469f-a165-70867728950e"
		notBuilt    = "API action 'ListExecutions with a mapRunArn' for service 'stepfunctions' not yet implemented"
	)

	synctest.Test(t, func(t *testing.T) {
		r := startMapRun(t, ``, 2)
		machine := arnPrefix + "m"
		long := strings.Repeat("t", 3097)

		tests := []struct {
			name        string
			give        obj
			wantStatus  int
			wantCode    string
			wantMessage string
		}{
			{
				"neither ARN",
				obj{},
				http.StatusBadRequest, codeValidation,
				one + "Must provide a StateMachine ARN or MapRun ARN",
			},
			{
				"both ARNs",
				obj{kStateMachineArn: machine, kMapRunArn: r.arn},
				http.StatusBadRequest, codeValidation,
				one + "Must provide either a StateMachine ARN or a MapRun ARN, not both",
			},
			{
				"a redrive filter of a machine",
				obj{kStateMachineArn: machine, kRedriveFilter: redriven},
				http.StatusBadRequest, codeValidation, one + onlyRedrive,
			},
			{
				"the other redrive filter of a machine",
				obj{kStateMachineArn: machine, kRedriveFilter: "NOT_REDRIVEN"},
				http.StatusBadRequest, codeValidation, one + onlyRedrive,
			},
			{
				"a redrive filter of a machine that there is not",
				obj{kStateMachineArn: machine, kRedriveFilter: "NOR"},
				http.StatusBadRequest, codeValidation, one + "Value 'NOR" + redrive,
			},
			{
				"a pending redrive of a machine",
				obj{kStateMachineArn: machine, kStatusFilter: pendingRedrive},
				http.StatusBadRequest, codeValidation, one + onlyPending,
			},
			{
				"both of a machine",
				obj{kStateMachineArn: machine, kStatusFilter: pendingRedrive, kRedriveFilter: redriven},
				http.StatusBadRequest, codeValidation, two + onlyPending + "; " + onlyRedrive,
			},
			{
				"a status of a machine that there is not",
				obj{kStateMachineArn: machine, kStatusFilter: "succeeded"},
				http.StatusBadRequest, codeValidation, one + "Value 'succeeded" + status + statuses,
			},
			{
				"a filter of a machine that does not exist",
				obj{kStateMachineArn: machine + "x", kRedriveFilter: redriven},
				http.StatusBadRequest, "StateMachineDoesNotExist", "State Machine Does Not Exist: '" + machine + "x'",
			},
			{
				"a map run", obj{kMapRunArn: r.arn}, http.StatusNotImplemented, "InternalFailure", notBuilt,
			},
			{
				"a map run with every filter",
				obj{kMapRunArn: r.arn, kStatusFilter: pendingRedrive, kRedriveFilter: "NOT_REDRIVEN", kMaxResults: 5},
				http.StatusNotImplemented, "InternalFailure", notBuilt,
			},
			{
				"filters of a map run that there are not",
				obj{kMapRunArn: r.arn, kStatusFilter: "DONE", kRedriveFilter: "NOR"},
				http.StatusBadRequest, codeValidation, two + "Value 'DONE" + status + statuses + "; Value 'NOR" + redrive,
			},
			{
				"a page size of a map run over 1000",
				obj{kMapRunArn: r.arn, kMaxResults: 1001},
				http.StatusBadRequest, codeValidation, one + "Value '1001' at 'maxResults' failed to satisfy " +
					"constraint: Member must have value less than or equal to 1000",
			},
			{
				"a token of a map run over 3096 characters",
				obj{kMapRunArn: r.arn, kNextToken: long},
				http.StatusBadRequest, codeValidation, one + "Value '" + long + "' at 'nextToken' failed to satisfy " +
					"constraint: Member must have length less than or equal to 3096",
			},
			{
				"a map run that does not exist",
				obj{kMapRunArn: unknown},
				http.StatusBadRequest, "ResourceNotFound",
				"Request references a resource that does not exist.",
			},
			{
				"an ARN that is not a map run's",
				obj{kMapRunArn: machine},
				http.StatusBadRequest, codeInvalidARN,
				"Invalid arn: '" + machine + "'",
			},
		}

		for _, tt := range tests {
			got, out := r.call(targetSFN, opListExec, tt.give)
			require.Equal(t, tt.wantStatus, got, "%s: %v", tt.name, out)
			require.Equal(t, tt.wantCode, out["__type"], tt.name)
			require.Equal(t, tt.wantMessage, out[kMessage], tt.name)
		}

		for filter, want := range map[string]int{
			statusRunning: 1, statusDone: 0, statusFailed: 0, statusAborted: 0, "TIMED_OUT": 0,
		} {
			out := r.ok(opListExec, obj{kStateMachineArn: machine, kStatusFilter: filter})
			require.Len(t, list(t, out, kExecutions), want, filter)
		}

		r.ok(opStop, obj{kExecutionArn: r.exec})
		synctest.Wait()
	})
}
