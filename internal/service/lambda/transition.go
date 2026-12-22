package lambda

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// transitions are the armed timers that turn a version Active and its update
// Successful, each with the function it runs. Lock order: a State's lock, then
// transitions.mu.
type transitions struct {
	mu    sync.Mutex
	armed map[*time.Timer]func()
	// delays are the delays the armed timers were set with.
	delays map[*time.Timer]time.Duration
	closed bool
	// running counts the callbacks armed and not yet stopped or ended.
	running sync.WaitGroup
}

// stop stops every armed timer and waits, until ctx ends, for a callback
// already running. Nothing is armed after it.
func (t *transitions) stop(ctx context.Context) {
	t.mu.Lock()
	t.closed = true

	for timer := range t.armed {
		if timer.Stop() {
			t.running.Done()
		}
	}

	t.armed = map[*time.Timer]func(){}
	t.delays = nil
	t.mu.Unlock()

	done := make(chan struct{})

	go func() {
		t.running.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
	}
}

// arm runs fn after delay, unless stop runs first.
func (t *transitions) arm(delay time.Duration, fn func()) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return
	}

	t.running.Add(1)

	var timer *time.Timer

	// The callback takes mu, which arm holds until timer is set.
	timer = time.AfterFunc(delay, func() {
		defer t.running.Done()

		t.mu.Lock()
		_, live := t.armed[timer]
		delete(t.armed, timer)
		delete(t.delays, timer)
		t.mu.Unlock()

		if live {
			fn()
		}
	})
	t.armed[timer] = fn

	if t.delays == nil {
		t.delays = map[*time.Timer]time.Duration{}
	}

	t.delays[timer] = delay
}

// pending is the delay of every armed timer.
func (t *transitions) pending() []time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()

	out := make([]time.Duration, 0, len(t.delays))
	for _, d := range t.delays {
		out = append(out, d)
	}

	return out
}

// fire runs, now, the function of every transition still armed, as its timer
// would when it ran out, and disarms it. A timer whose callback has started
// and not yet taken mu finds itself disarmed and runs nothing, so each
// function runs once, here. A callback that took mu before fire is no longer
// armed and finishes on its own.
func (t *transitions) fire() {
	t.mu.Lock()

	due := make([]func(), 0, len(t.armed))
	stopped := 0

	for timer, fn := range t.armed {
		due = append(due, fn)

		if timer.Stop() {
			stopped++
		}
	}

	clear(t.armed)
	clear(t.delays)
	t.mu.Unlock()

	for _, fn := range due {
		fn()
	}

	// A stopped timer's callback never runs, so it never ends its count.
	for range stopped {
		t.running.Done()
	}
}

// UUID version 4 bits, as Python's uuid4 sets them.
const (
	uuidVersionKeep = 0x0f
	uuidVersion4    = 0x40
	uuidVariantKeep = 0x3f
	uuidVariant     = 0x80
)

// newRevision is a RevisionId, a random version 4 UUID: a new one for every
// change to a version or alias, as LocalStack's long_uid gives.
func newRevision() string {
	var id [16]byte

	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(id[:])

	id[6] = id[6]&uuidVersionKeep | uuidVersion4
	id[8] = id[8]&uuidVariantKeep | uuidVariant

	h := hex.EncodeToString(id[:])

	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// randomID is 16 random bytes in hex: a Code.Location id, or the internal
// revision of a version.
func randomID() string {
	var id [16]byte

	// crypto/rand.Read never returns an error.
	_, _ = rand.Read(id[:])

	return hex.EncodeToString(id[:])
}

// start marks v, a version of fn in the State s, as starting and arms its
// transition. The caller holds s's lock for writing.
func (p *Provider) start(s *State, fn *function, v *version) {
	gen := p.gen.Add(1)
	v.starting, v.gen = true, gen
	name, qualifier := fn.Name, v.Qualifier

	p.timers.arm(p.delay, func() {
		if p.settle(s, name, qualifier, gen) {
			p.changed(serviceName)
		}
	})
}

// settle ends the transition gen of a version: it turns Active, its update
// Successful, with a new revision. It reports whether it changed the version,
// which it does not when the function or version is gone, or another
// transition was armed since. gen is unique across the provider, so a
// function deleted and created again under the same name is not settled by
// the old one's timer.
func (*Provider) settle(s *State, name, qualifier string, gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	fn := s.functions[name]
	if fn == nil {
		return false
	}

	v := fn.Versions[qualifier]
	if v == nil || v.gen != gen || !v.starting {
		return false
	}

	v.starting = false
	v.Status.settle()
	v.RevisionID = newRevision()

	return true
}
