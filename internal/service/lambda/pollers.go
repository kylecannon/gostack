package lambda

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

// How a poller paces itself, as LocalStack's EsmWorker does by default: a
// poll a second while there are records, backing off to one every 10 s while
// the source is empty and to one a minute while it fails.
const (
	pollInterval    = time.Second
	emptyBackoff    = time.Second
	emptyBackoffMax = 10 * time.Second
	errorBackoff    = 2 * time.Second
	errorBackoffMax = time.Minute
	// backoffGrowth and backoffJitter are ExponentialBackoff's multiplier and
	// randomization factor.
	backoffGrowth = 1.5
	backoffJitter = 0.5
)

// errEmptyPoll is a poll that found no records.
var errEmptyPoll = errors.New("the event source is empty")

// backoff is LocalStack's ExponentialBackoff: each wait is the interval
// jittered by half either way, and the interval grows by half up to max.
type backoff struct {
	initial, max time.Duration
	interval     time.Duration
}

func (b *backoff) next() time.Duration {
	if b.interval == 0 {
		b.interval = b.initial
	}

	low := float64(b.interval) * (1 - backoffJitter)
	wait := time.Duration(low + rand.Float64()*float64(b.interval)*2*backoffJitter) //nolint:gosec // pacing

	b.interval = min(b.max, time.Duration(float64(b.interval)*backoffGrowth))

	return wait
}

func (b *backoff) reset() {
	b.interval = 0
}

// A source is what a poller reads: an SQS queue or a DynamoDB stream. A poll
// hands what it read to the function and returns errEmptyPoll when there was
// nothing.
type source interface {
	poll(ctx context.Context) error
}

// poller is the goroutine that polls one enabled mapping's source.
type poller struct {
	cancel context.CancelFunc
}

// pollers runs the pollers. Lock order: a State's lock, then pollers.mu. A
// poller takes its State's lock only to report its state, never while it
// reads its source or runs the function.
type pollers struct {
	mu     sync.Mutex
	closed bool
	// ctx ends at shutdown, and with it every poller's.
	ctx    context.Context //nolint:containedctx // the lifetime of the pollers, not a request's.
	cancel context.CancelFunc
	work   sync.WaitGroup
	// live counts the pollers running.
	live atomic.Int64
	// scale multiplies every wait of a poller, 1 but in tests.
	scale float64
}

func newPollers() *pollers {
	ctx, cancel := context.WithCancel(context.Background())

	return &pollers{ctx: ctx, cancel: cancel, scale: 1}
}

// paced is d as the pollers wait it.
func (ps *pollers) paced(d time.Duration) time.Duration {
	return time.Duration(float64(d) * ps.scale)
}

// start runs run on a goroutine of its own, unless shutdown has begun, when
// it returns nil.
func (ps *pollers) start(run func(ctx context.Context, self *poller)) *poller {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	if ps.closed {
		return nil
	}

	ctx, cancel := context.WithCancel(ps.ctx)
	self := &poller{cancel: cancel}

	ps.live.Add(1)

	ps.work.Go(func() {
		defer ps.live.Add(-1)
		defer cancel()

		run(ctx, self)
	})

	return self
}

// shutdown stops every poller and lets none start after it.
func (ps *pollers) shutdown() {
	ps.mu.Lock()
	ps.closed = true
	ps.mu.Unlock()

	ps.cancel()
}

// close stops every poller and waits for them, until ctx ends.
func (ps *pollers) close(ctx context.Context) {
	ps.shutdown()

	done := make(chan struct{})

	go func() {
		ps.work.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
	}
}

// arm starts the poller of the enabled mapping m. A source Lambda cannot read
// has no poller and reports Enabled at once. Before the in-process client is
// bound, nothing starts: bind arms the mappings then. The caller holds s's
// lock for writing.
func (p *Provider) arm(s *State, accountID, region string, m *mapping) {
	if !p.bound.Load() || m.poll != nil {
		return
	}

	src := p.sourceOf(accountID, region, m)
	if src == nil {
		m.Config.State = new(mappingEnabled)

		return
	}

	uuid := m.uuid()

	m.poll = p.pollers.start(func(ctx context.Context, self *poller) {
		p.pollLoop(ctx, s, uuid, self, src)
	})
}

// disarm stops the poller of m, if it has one. It does not wait: the poller
// ends at its next step. The caller holds the State's lock for writing.
func (*Provider) disarm(m *mapping) {
	if m.poll != nil {
		m.poll.cancel()
		m.poll = nil
	}
}

// armAll starts the pollers of every enabled mapping that has none, which a
// restored snapshot leaves so.
func (p *Provider) armAll() {
	p.states.Range(func(accountID, region string, s *State) bool {
		s.mu.Lock()
		defer s.mu.Unlock()

		for _, m := range s.orderedMappings() {
			if m.Enabled {
				p.arm(s, accountID, region, m)
			}
		}

		return true
	})
}

// pollLoop polls src until ctx ends, as EsmWorker.poller_loop does: the
// mapping is Enabled once it starts, and each poll is followed by a wait.
func (p *Provider) pollLoop(ctx context.Context, s *State, uuid string, self *poller, src source) {
	p.reportEnabled(s, uuid, self)

	empty := backoff{initial: emptyBackoff, max: emptyBackoffMax}
	failing := backoff{initial: errorBackoff, max: errorBackoffMax}

	for {
		wait := pollInterval

		err := src.poll(ctx)

		switch {
		case ctx.Err() != nil:
			return
		case err == nil:
			empty.reset()
			failing.reset()
		case errors.Is(err, errEmptyPoll):
			wait = empty.next()
		default:
			slog.Error("Lambda event source mapping poll failed", "uuid", uuid, "error", err)

			wait = failing.next()
		}

		if !sleep(ctx, p.pollers.paced(wait)) {
			return
		}
	}
}

// reportEnabled sets the mapping uuid Enabled, unless self is no longer its
// poller.
func (p *Provider) reportEnabled(s *State, uuid string, self *poller) {
	s.mu.Lock()

	m := s.mappings[uuid]

	live := m != nil && m.poll == self
	if live {
		m.Config.State = new(mappingEnabled)
	}

	s.mu.Unlock()

	if live {
		p.changed(serviceName)
	}
}
