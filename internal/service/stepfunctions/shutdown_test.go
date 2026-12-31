package stepfunctions_test

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// TestCloseStopsExecutions aborts the executions still running when the
// service closes, and no timer of theirs is left: synctest.Test returning
// proves no goroutine of the bubble outlives Close.
func TestCloseStopsExecutions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := stepfunctions.New(nil)
		l := &local{t: t, h: handlerFor(t, p, nil)}
		exec := l.start(l.machine("w", waitHour, nil), `{}`, nil)
		synctest.Wait()

		p.Close(t.Context())

		require.Equal(t, "ABORTED", l.ok(opDescribeExec, obj{kExecutionArn: exec})[kStatus])
	})
}

// TestStartAfterShutdown refuses an execution started once the service began to
// shut down, as Close may have stopped those there were and nothing would stop
// it. A repeat of a start from before is answered as ever.
func TestStartAfterShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := stepfunctions.New(nil)
		l := &local{t: t, h: handlerFor(t, p, nil)}
		machine := l.machine("w", waitHour, nil)
		exec := l.start(machine, `{}`, obj{kName: runName})

		p.Shutdown()
		require.Equal(t, exec, l.start(machine, `{}`, obj{kName: runName}))

		refused := func() {
			status, out := l.call(targetSFN, opStart, obj{kStateMachineArn: machine, kInput: `{}`})
			require.Equal(t, http.StatusInternalServerError, status)
			require.Equal(t, "the service is shutting down", out[kMessage])
		}

		refused()
		p.Close(t.Context())
		refused()
		require.Len(t, list(t, l.ok(opListExec, obj{kStateMachineArn: machine}), kExecutions), 1)
	})
}

// TestStartSyncExecutionStops stops an EXPRESS run whose StartSyncExecution
// gave up, whether its caller went away or the gateway began to shut down:
// nothing could read the run's outcome afterwards. The run's log ends with
// its abort.
func TestStartSyncExecutionStops(t *testing.T) {
	tests := []struct {
		name       string
		giveStop   func(p *stepfunctions.Provider, cancel context.CancelFunc)
		wantStatus int
	}{
		{
			name:       "caller went away",
			giveStop:   func(_ *stepfunctions.Provider, cancel context.CancelFunc) { cancel() },
			wantStatus: http.StatusInternalServerError,
		},
		{
			name:       "shutdown",
			giveStop:   func(p *stepfunctions.Provider, _ context.CancelFunc) { p.Shutdown() },
			wantStatus: http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := stepfunctions.New(nil)
				l := &local{t: t, h: handlerFor(t, p, nil)}
				l.logs("CreateLogGroup", obj{kLogGroupName: logGroup})

				logging := obj{kLevel: levelAll, kDestinations: []any{logDestination(logGroup)}}
				machine := l.machine("w", waitHour, obj{kType: express, kLoggingConfiguration: logging})

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				answered := make(chan int, 1)

				go func() {
					status, _ := l.callContext(ctx, targetSFN, opStartSync, obj{kStateMachineArn: machine, kInput: `{}`})
					answered <- status
				}()

				synctest.Wait()
				tt.giveStop(p, cancel)

				require.Equal(t, tt.wantStatus, <-answered)
				synctest.Wait()

				records := l.records(machine)
				require.NotEmpty(t, records)
				require.Equal(t, evExecAborted, records[len(records)-1].Type)
			})
		})
	}
}
