package lambda

import "time"

// SetTransitionDelay sets how long p's versions stay Pending or InProgress.
func SetTransitionDelay(p *Provider, d time.Duration) {
	p.delay = d
}

// SettleAll ends every transition of p now, as its timer would, and stops
// the timers, so a benchmark changes a function again without a conflict and
// without timers piling up.
func SettleAll(p *Provider) {
	p.timers.mu.Lock()

	for timer := range p.timers.armed {
		if timer.Stop() {
			p.timers.running.Done()
		}
	}

	clear(p.timers.armed)
	p.timers.mu.Unlock()

	p.states.Range(func(_, _ string, s *State) bool {
		s.mu.Lock()
		defer s.mu.Unlock()

		for _, fn := range s.functions {
			for _, v := range fn.Versions {
				if v.starting {
					v.starting = false
					v.Status.settle()
					v.RevisionID = newRevision()
				}
			}
		}

		return true
	})
}

// TaggableARNPattern is the pattern a tag call's Resource must match.
const TaggableARNPattern = taggableARNPattern
