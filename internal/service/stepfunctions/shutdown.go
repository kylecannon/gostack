package stepfunctions

import (
	"context"
	"time"

	"github.com/kylecannon/gostack/internal/store"
)

// Shutdown releases every StartSyncExecution still waiting for its run, so
// that the gateway's drain does not wait on a Wait state. It may be called
// more than once.
func (p *Provider) Shutdown() {
	p.stopOnce.Do(func() { close(p.stopping) })
}

// Close stops every execution still running and then the timer heap, so no
// timer fires after it returns. Executions are not saved, so stopping them
// loses nothing a restart would have kept.
func (p *Provider) Close(context.Context) {
	p.Shutdown()
	stopRuns(p.states)
	p.timers.close()
}

// stopRuns stops every execution of every State. Each State's runs are
// collected under its lock and stopped after it is released: an express run
// ending takes the lock to drop itself. The run to stop is the one an execution
// has by then: a redrive that got in after its State was read stored one, and
// none gets in later, as Shutdown was called first.
func stopRuns(states *store.Bundle[State]) {
	var runs []*execution

	states.Range(func(_, _ string, s *State) bool {
		s.mu.Lock()
		for _, e := range s.executions {
			runs = append(runs, e)
		}
		s.mu.Unlock()

		return true
	})

	for _, e := range runs {
		e.run.Load().Stop(nil, nil, time.Now())
	}
}
