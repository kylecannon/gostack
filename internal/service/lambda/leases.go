package lambda

import (
	"errors"
	"sync"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/awserr"
)

// initProvisioned and initOnDemand are AWS_LAMBDA_INITIALIZATION_TYPE: an
// environment that runs on provisioned concurrency, or one started for an
// invocation.
const (
	initProvisioned = "provisioned-concurrency"
	initOnDemand    = "on-demand"
)

// leases count the invocations running, as LocalStack's CountingService does:
// on-demand ones by function and those on provisioned concurrency by
// version. Every invocation takes a lease before it takes an environment and
// hands it back when it ends.
//
// Lock order: a State's lock, then leases.mu. Neither is held across a
// Docker call or a wait for an invocation.
type leases struct {
	mu sync.Mutex
	// onDemand is the invocations running on-demand, by functionKey.
	onDemand map[string]int
	// unreserved is the on-demand invocations running of functions that had
	// no reservation when they took their lease, by account and region
	// (placeKey): with State.allocated, all a lease of such a function reads.
	unreserved map[string]int
	// provisioned is the invocations running on provisioned concurrency, by
	// the version's key.
	provisioned map[string]int
}

func newLeases() *leases {
	return &leases{onDemand: map[string]int{}, unreserved: map[string]int{}, provisioned: map[string]int{}}
}

// lease reserves the right to run an invocation of spec's version, as
// LocalStack's get_invocation_lease does: free provisioned concurrency of the
// version, or of an alias that routes to it, first; then the function's
// reserved concurrency less what its versions provision; then the account's
// unreserved concurrency. It answers the spec the invocation runs, whose
// environment is a provisioned one when the lease is, and the function that
// hands the lease back. With none free it answers 429.
func (p *Provider) lease(spec *runSpec) (*runSpec, func(), error) {
	s := p.stateAt(spec.account, spec.region)
	l := p.leases

	s.mu.RLock()
	defer s.mu.RUnlock()

	l.mu.Lock()
	defer l.mu.Unlock()

	fn := s.functions[spec.name]
	fnKey := functionKey(spec.account, spec.region, spec.name)

	if fn != nil {
		if pc, config, ok := fn.provisionedFor(spec.qualifier); ok && pc.ready() {
			key := spec.key()
			if int(pc.Requested)-l.provisioned[key] > 0 {
				l.provisioned[key]++

				run := *spec
				run.provisioned, run.config, run.configGen = true, config, pc.gen

				return &run, func() { l.release(l.provisioned, key) }, nil
			}
		}
	}

	if fn != nil && fn.Reserved != nil {
		if int(*fn.Reserved)-int(fn.provisionedSum())-l.onDemand[fnKey] <= 0 {
			return nil, nil, throttled()
		}

		l.onDemand[fnKey]++

		return spec, func() { l.release(l.onDemand, fnKey) }, nil
	}

	// Every function's reservation or provisioned configs, and the on-demand
	// invocations of those with no reservation, as LocalStack's walk of the
	// account's functions sums them. An invocation counts here until it
	// ends, even when its function takes a reservation meanwhile.
	place := placeKey(spec.account, spec.region)
	if concurrentExecutions-s.allocated-l.unreserved[place] <= 0 {
		return nil, nil, throttled()
	}

	l.onDemand[fnKey]++
	l.unreserved[place]++

	return spec, func() {
		l.mu.Lock()
		defer l.mu.Unlock()

		l.take(l.onDemand, fnKey)
		l.take(l.unreserved, place)
	}, nil
}

// placeKey is the key of an account and region.
func placeKey(account, region string) string {
	return account + "/" + region
}

// release hands back one lease counted in counts under key.
func (l *leases) release(counts map[string]int, key string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.take(counts, key)
}

// take counts one lease less in counts under key. The caller holds mu.
func (*leases) take(counts map[string]int, key string) {
	if counts[key] <= 1 {
		delete(counts, key)

		return
	}

	counts[key]--
}

// running is the number of leases held, for tests that check none is left.
func (l *leases) running() int {
	l.mu.Lock()
	defer l.mu.Unlock()

	n := 0
	for _, c := range l.onDemand {
		n += c
	}

	for _, c := range l.provisioned {
		n += c
	}

	return n
}

// throttled is the 429 of an invocation with no concurrency free.
func throttled() error {
	return (&lambdaapi.TooManyRequestsException{
		Type: user(), Reason: new("ReservedFunctionConcurrentInvocationLimitExceeded"),
	}).Err("Rate Exceeded.")
}

// isThrottled reports whether err is the 429 of throttled.
func isThrottled(err error) bool {
	var ae *awserr.Error

	return errors.As(err, &ae) && ae.Code == "TooManyRequestsException"
}
