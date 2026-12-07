package lambda

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// SetTransitionDelay sets how long p's versions stay Pending or InProgress.
func SetTransitionDelay(p *Provider, d time.Duration) {
	p.delay = d
}

// SettleAll ends every transition of p now, through the function its timer
// would run, so a test or benchmark reads the state a transition ends in
// without waiting on the clock, and changes a function again without a
// conflict.
func SettleAll(p *Provider) {
	p.timers.fire()
}

// TaggableARNPattern is the pattern a tag call's Resource must match.
const TaggableARNPattern = taggableARNPattern

// SetRequestLimit sets the longest CreateFunction and UpdateFunctionCode body
// p takes, so a test raises a small cap without 70 MB bodies.
func SetRequestLimit(p *Provider, limit int64) {
	p.requestLimit = limit
}

// SetConnect makes p reach its container engine through connect.
func SetConnect(p *Provider, connect func(context.Context) (Engine, error)) {
	p.connect = connect
}

// LoseEngine makes p forget the container engine it connected to and fail
// every later connect, as if Docker went away after an Invoke found it.
func LoseEngine(p *Provider) {
	p.engineMu.Lock()
	defer p.engineMu.Unlock()

	p.engine = nil
	p.connect = func(context.Context) (Engine, error) { return nil, errors.New("the engine went away") }
}

// HoldTries makes every try of an Event invocation wait until the returned
// function is called.
func HoldTries(p *Provider) func() {
	gate := make(chan struct{})
	p.beforeTry = func() { <-gate }

	return sync.OnceFunc(func() { close(gate) })
}

// ReadTransfer takes p's transfer lock for reading, as an ordinary write
// does, and returns the function that hands it back. A call that takes the
// lock for writing waits until then.
func ReadTransfer(p *Provider) func() {
	p.transfer.RLock()

	return sync.OnceFunc(p.transfer.RUnlock)
}

// FireRetries runs, now, every retry of an Event invocation still waiting on
// its timer.
func FireRetries(p *Provider) {
	p.later.fire()
}

// WaitWork waits for p's starts, removals and Event invocations in flight.
func WaitWork(p *Provider) {
	p.envs.work.Wait()
}

// Leftover is how many container removals p keeps for Close to try again.
func Leftover(p *Provider) int {
	p.envs.mu.Lock()
	defer p.envs.mu.Unlock()

	return len(p.envs.leftover)
}

// SetPollScale multiplies every wait of p's pollers by scale, so a test
// reads a source without waiting out LocalStack's pacing.
func SetPollScale(p *Provider, scale float64) {
	p.pollers.scale = scale
}

// LivePollers is how many of p's pollers run.
func LivePollers(p *Provider) int {
	return int(p.pollers.live.Load())
}

// RemoveIdle removes every idle container of p and waits until they are
// gone, so the next invocation of each version starts a container.
func RemoveIdle(p *Provider) {
	p.retire(context.Background(), "")
	p.envs.work.Wait()
}

// Leases is how many invocations of p hold a concurrency lease.
func Leases(p *Provider) int {
	return p.leases.running()
}

// PendingRetries is how many retries of Event invocations wait on a timer.
func PendingRetries(p *Provider) int {
	p.later.mu.Lock()
	defer p.later.mu.Unlock()

	return len(p.later.armed)
}

// RetryDelays is the delay of every retry of an Event invocation waiting on
// its timer.
func RetryDelays(p *Provider) []time.Duration {
	return p.later.pending()
}

// Allocated is the allocation the State of account and region keeps, and
// what a walk of its functions sums.
func Allocated(p *Provider, account, region string) (int, int) {
	s := p.stateAt(account, region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	walked := 0
	for _, fn := range s.functions {
		walked += fn.allocation()
	}

	return s.allocated, walked
}

// Lease takes a lease for an invocation of the version qualifier of the
// function name in account and region, as an invocation does, and answers
// the function that hands it back.
func Lease(p *Provider, account, region, name, qualifier string) (func(), error) {
	_, done, err := p.lease(&runSpec{account: account, region: region, name: name, qualifier: qualifier})

	return done, err
}

// URLIndex is what p's URL index holds and what a walk of every State's
// functions finds, each as the sorted "<region>/<id> <account> <ARN>" lines.
func URLIndex(p *Provider) ([]string, []string) {
	var walked []string

	p.states.Range(func(a, r string, s *State) bool {
		s.mu.RLock()
		defer s.mu.RUnlock()

		for _, fn := range s.functions {
			for _, u := range fn.URLs {
				walked = append(walked, urlKey(r, u.ID)+" "+a+" "+u.FunctionARN)
			}
		}

		return true
	})

	p.urls.mu.RLock()
	defer p.urls.mu.RUnlock()

	var indexed []string

	for key, claims := range p.urls.byID {
		for _, c := range claims {
			indexed = append(indexed, key+" "+c.account+" "+c.arn)
		}
	}

	slices.Sort(walked)
	slices.Sort(indexed)

	return indexed, walked
}
