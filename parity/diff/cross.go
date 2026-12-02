package main

import (
	"context"
	"sync"
)

// runPair runs a case on both sides at once and answers each side's calls. A
// case with a Cross step runs in three stages, each on both sides at once:
// setup and body, then Cross with the other side's session as peer, then
// teardown. So a call of one side can use what the other side answered, such
// as a ciphertext or a signature made under key material both sides imported,
// and the two answers are still compared in order: each side makes the same
// calls with the other's values.
func runPair(ctx context.Context, c *Case, sa, sb *Session) (a, b []Call) {
	both := func(fa, fb func()) {
		var wg sync.WaitGroup
		wg.Go(fa)
		wg.Go(fb)
		wg.Wait()
	}

	if c.Cross == nil {
		both(func() { a = sa.run(ctx, c) }, func() { b = sb.run(ctx, c) })

		return a, b
	}

	first := *c
	first.Teardown = nil

	both(func() { sa.run(ctx, &first) }, func() { sb.run(ctx, &first) })
	// Each side's kept values are final once both bodies are done, and the
	// Cross step only reads the peer's. Its calls are body calls, whether or
	// not the case has a body.
	sa.phase, sb.phase = phaseBody, phaseBody
	both(func() { c.Cross(ctx, sa, sb) }, func() { c.Cross(ctx, sb, sa) })

	if c.Teardown != nil {
		end := func(s *Session) {
			s.phase = phaseTeardown
			c.Teardown(context.WithoutCancel(ctx), s)
		}
		both(func() { end(sa) }, func() { end(sb) })
	}

	return sa.calls, sb.calls
}

// keep stores v under name for the peer's Cross step. A body calls it with
// the raw bytes of an answer, before normalization.
func (s *Session) keep(name string, v []byte) {
	if s.kept == nil {
		s.kept = map[string][]byte{}
	}

	s.kept[name] = v
}

// keptBy answers what the session's body kept under name, nil when it kept
// nothing, such as when the call that made it answered an error.
func (s *Session) keptBy(name string) []byte { return s.kept[name] }
