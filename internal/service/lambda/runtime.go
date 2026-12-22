package lambda

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/container"
)

const (
	// callbackPrefix is the path lambda-runtime-init reports to, as
	// LocalStack's executor_endpoint.py serves it.
	callbackPrefix = "/_localstack_lambda/"
	// removeTimeout bounds the removal of a container outside Close.
	removeTimeout = 30 * time.Second
	// removeFanOut is how many removals Close sends the daemon at once.
	removeFanOut = 8
	// idBytes is the length of an environment's id, 32 hex digits as
	// LocalStack's.
	idBytes = 16
)

var (
	// errShutdown ends a wait for a container when gostack shuts down.
	errShutdown = errors.New("gostack is shutting down")
	// errStartupTimeout is a container that did not report ready in time.
	errStartupTimeout = errors.New("the execution environment did not start in time")
)

// Engine is what Lambda needs of the container runtime its functions run in.
// *container.Docker implements it.
type Engine interface {
	EnsureImage(ctx context.Context, image string, platform container.Platform) error
	Repull(ctx context.Context, image string, platform container.Platform) error
	ImageConfig(ctx context.Context, image string) (container.ImageConfig, error)
	Create(ctx context.Context, spec container.Spec) (string, error)
	Copy(ctx context.Context, id, dir string, content io.Reader) error
	Start(ctx context.Context, id string) error
	Inspect(ctx context.Context, idOrName, network string) (container.Endpoint, error)
	Remove(ctx context.Context, idOrName string) error
}

// runSpec is what an environment starts from: a version as it was read under
// its State's lock, so nothing reads the version after the lock is released.
type runSpec struct {
	// fn is the function the version belongs to, which an asynchronous
	// invocation is tied to. Only its identity is compared once the lock is
	// released, never its fields.
	fn                    *function
	account, region, name string
	// qualifier is the version's: $LATEST or a number.
	qualifier string
	// revision tells a version's configuration and code apart from what it
	// was before an update.
	revision                     string
	runtime, handler, role, arch string
	timeout, memory              int32
	env                          map[string]string
	code                         *codeRef
	// image is the URI of an Image function's own image, which it runs in
	// place of a runtime's; imageConfig overrides what that image runs.
	image       string
	imageConfig lambdaapi.ImageConfig
	// layers are the packages of the version's layers, unpacked into /opt in
	// order.
	layers                 []*codeRef
	logFormat, appLogLevel string
	// provisioned marks an environment of provisioned concurrency, which
	// invocations on provisioned concurrency take and no other.
	provisioned bool
	// config and configGen are the qualifier and gen of the provisioned
	// concurrency config a provisioned environment runs for: one deleted or
	// put again since retires it.
	config    string
	configGen uint64
}

// provisionedKey ends the key of a version's provisioned environments.
const provisionedKey = "provisioned/"

// key is the version the environment runs, and whether it is provisioned.
func (s *runSpec) key() string {
	key := functionKey(s.account, s.region, s.name) + s.qualifier + "/"
	if s.provisioned {
		key += provisionedKey
	}

	return key
}

// initType is the environment's AWS_LAMBDA_INITIALIZATION_TYPE.
func (s *runSpec) initType() string {
	if s.provisioned {
		return initProvisioned
	}

	return initOnDemand
}

// functionKey is the prefix of every key of a function's versions.
func functionKey(account, region, name string) string {
	return account + "/" + region + "/" + name + "/"
}

// host is where a function's container goes and how it reaches gostack.
type host struct {
	// network is the network the container joins; empty is Docker's default.
	network string
	// address is gostack's address, host:port, as the container reaches it.
	address string
	// prefix starts every container's name: gostack's container's name, or
	// MAIN_CONTAINER_NAME.
	prefix string
}

// environments are the containers functions run in, each running one
// invocation at a time. A container that finishes an invocation waits idle
// for the next one of its version, on a timer, without a goroutine.
//
// Lock order: a State's lock, then environments.mu, then an environment's
// mu; and a State's lock, then Provider.engineMu. DeleteFunction retires a
// function's environments under its State's lock, and retire takes engineMu
// after it lets go of environments.mu, so engineMu and environments.mu are
// never held together. engineMu is held across the first ping and inspect of
// Docker and no lock is taken under it. Neither environments.mu nor an
// environment's mu is held across a Docker call, an HTTP call or a wait for a
// container. Invoke copies what it needs of the version (runSpec) under the
// State's lock and lets go of it before it takes an environment; a new
// environment reads the State again once it is in byID (current).
type environments struct {
	mu     sync.Mutex
	closed bool
	// byID is every environment that has a container or is making one: the
	// callbacks find theirs here, and Close removes them all.
	byID map[string]*environment
	// idle is the environments waiting for an invocation, by version key.
	idle map[string][]*environment
	// leftover is the containers whose removal failed after their environment
	// left byID; Close tries them again.
	leftover []string
	// work counts the starts, removals and Event invocations in flight, which
	// Close waits for. It is added to only under mu, while closed is false.
	work sync.WaitGroup
	// stopping ends at shutdown, and with it every wait for a container or
	// an image.
	stopping context.Context //nolint:containedctx // the pool's lifetime, which shutdown ends
	stop     context.CancelFunc
}

func newEnvironments() *environments {
	stopping, stop := context.WithCancel(context.Background())

	return &environments{
		byID: map[string]*environment{}, idle: map[string][]*environment{}, stopping: stopping, stop: stop,
	}
}

// environment is one container of a version.
type environment struct {
	id, key, revision string
	// name is the container's name, by which it is removed even while its
	// create has not answered.
	name string
	// group and stream are the log group and stream its output goes to.
	account, region, group, stream string
	// addr is where lambda-runtime-init takes invocations. It is set before
	// the environment is first handed out and never changes after.
	addr string

	// ready receives the startup outcome once.
	ready chan startup

	// provisioned marks an environment of provisioned concurrency: it waits
	// idle with no keep-alive until its config is deleted or replaced, as
	// LocalStack arms the keep-alive of on-demand environments only.
	provisioned bool

	mu      sync.Mutex
	current *invocation
	// timer is the keep-alive of an idle on-demand environment, nil for a
	// provisioned one.
	timer *time.Timer
	// retired marks an environment whose version changed or went away: it is
	// removed when its invocation ends.
	retired bool
}

// stopTimer stops the environment's keep-alive, when it has one.
func (e *environment) stopTimer() {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.timer != nil {
		e.timer.Stop()
	}
}

// startup is what lambda-runtime-init reported at startup: ready, or failed
// with the error payload.
type startup struct {
	failed  bool
	payload []byte
}

// invocation is the one invocation an environment runs.
type invocation struct {
	id   string
	logs string
	done chan result
}

// result is what an invocation answered.
type result struct {
	payload []byte
	failed  bool
	logs    string
}

// startError is an environment that reported an error at startup, with the
// payload Invoke answers.
type startError struct {
	payload []byte
}

func (e *startError) Error() string {
	return "the execution environment failed to start: " + string(e.payload)
}

// randomHex is n random bytes as hex.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)

	return hex.EncodeToString(b)
}

// acquire hands out an idle environment of spec's version, or starts one.
// The caller releases or discards it.
func (p *Provider) acquire(ctx context.Context, eng Engine, spec *runSpec, h host) (*environment, error) {
	envs := p.envs
	key := spec.key()

	envs.mu.Lock()

	if envs.closed {
		envs.mu.Unlock()

		return nil, errShutdown
	}

	var stale []*environment

	for pool := envs.idle[key]; len(pool) > 0; pool = envs.idle[key] {
		e := pool[len(pool)-1]
		envs.idle[key] = pool[:len(pool)-1]

		e.stopTimer()

		if e.revision == spec.revision {
			envs.mu.Unlock()
			envs.removeAll(ctx, eng, stale)

			return e, nil
		}

		delete(envs.byID, e.id)
		stale = append(stale, e)
	}

	e := &environment{
		id: randomHex(idBytes), key: key, revision: spec.revision, account: spec.account, region: spec.region,
		group: "/aws/lambda/" + spec.name, ready: make(chan startup, 1), provisioned: spec.provisioned,
	}
	e.name = containerName(h.prefix, spec.name, e.id)
	e.stream = p.now().UTC().Format("2006/01/02") + "/[" + spec.qualifier + "]" + e.id
	envs.byID[e.id] = e
	envs.work.Add(1)
	envs.mu.Unlock()

	defer envs.work.Done()

	p.retireIfGone(spec, e)
	envs.removeAll(ctx, eng, stale)

	err := p.startContainer(ctx, eng, spec, h, e)
	if err != nil {
		envs.mu.Lock()
		delete(envs.byID, e.id)
		envs.mu.Unlock()

		envs.remove(ctx, eng, e.name)

		return nil, err
	}

	return e, nil
}

// containerName is LocalStack's <main container>-lambda-<function>-<id>.
func containerName(prefix, function, id string) string {
	return strings.ReplaceAll(prefix+"-lambda-"+strings.ToLower(function), "_", "-") + "-" + id
}

// retireIfGone retires e, new in byID, when its version changed or went
// after spec was read: a retire in between found nothing to retire, while
// one after the insert finds e.
func (p *Provider) retireIfGone(spec *runSpec, e *environment) {
	if p.current(spec) {
		return
	}

	e.mu.Lock()
	e.retired = true
	e.mu.Unlock()
}

// current reports whether spec's version is still the one its function has:
// the function and version are there, at spec's revision, and, for a
// provisioned environment, its config is the one it was started for.
func (p *Provider) current(spec *runSpec) bool {
	s := p.stateAt(spec.account, spec.region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	fn := s.functions[spec.name]
	if fn == nil {
		return false
	}

	v := fn.Versions[spec.qualifier]
	if v == nil || v.RevisionID != spec.revision {
		return false
	}

	if spec.provisioned {
		c, ok := fn.Provisioned[spec.config]

		return ok && c.gen == spec.configGen
	}

	return true
}

// release hands an environment back after an invocation that ended in a
// result: it waits idle for keepAlive, unless it was retired, Close has run,
// or keepAlive is not positive, which removes it at once, as LocalStack's
// LAMBDA_KEEPALIVE_MS=0 does. A provisioned environment waits idle with no
// keep-alive, until it is retired.
func (p *Provider) release(ctx context.Context, eng Engine, e *environment, keepAlive time.Duration) {
	envs := p.envs

	envs.mu.Lock()

	e.mu.Lock()
	retired := e.retired
	e.mu.Unlock()

	if envs.closed || retired || (keepAlive <= 0 && !e.provisioned) {
		envs.mu.Unlock()
		p.discard(ctx, eng, e)

		return
	}

	envs.idle[e.key] = append(envs.idle[e.key], e)

	if e.provisioned {
		envs.mu.Unlock()

		return
	}

	// The timer outlives the call, so it keeps none of its cancellation.
	detached := context.WithoutCancel(ctx)

	e.mu.Lock()
	e.timer = time.AfterFunc(keepAlive, func() { envs.expire(detached, eng, e) })
	e.mu.Unlock()

	envs.mu.Unlock()
}

// discard removes an environment that cannot run another invocation: its
// invocation failed, or it was retired. Close removes the ones it found
// itself.
func (p *Provider) discard(ctx context.Context, eng Engine, e *environment) {
	envs := p.envs

	envs.mu.Lock()

	_, live := envs.byID[e.id]
	delete(envs.byID, e.id)

	if !live || envs.closed {
		envs.mu.Unlock()

		return
	}

	envs.work.Add(1)
	envs.mu.Unlock()

	go func() {
		defer envs.work.Done()

		envs.remove(ctx, eng, e.name)
	}()
}

// expire removes an environment that waited idle for its keep-alive, unless
// an invocation took it first.
func (envs *environments) expire(ctx context.Context, eng Engine, e *environment) {
	envs.mu.Lock()

	if envs.closed || !envs.takeIdle(e) {
		envs.mu.Unlock()

		return
	}

	delete(envs.byID, e.id)
	envs.work.Add(1)
	envs.mu.Unlock()

	defer envs.work.Done()

	envs.remove(ctx, eng, e.name)
}

// takeIdle removes e from the idle pool and reports whether it was there.
// The caller holds mu.
func (envs *environments) takeIdle(e *environment) bool {
	pool := envs.idle[e.key]
	for i, x := range pool {
		if x == e {
			envs.idle[e.key] = append(pool[:i:i], pool[i+1:]...)
			if len(envs.idle[e.key]) == 0 {
				delete(envs.idle, e.key)
			}

			return true
		}
	}

	return false
}

// retire removes the idle environments whose key starts with prefix, every
// one when prefix is empty, and marks the busy ones to be removed when their
// invocation ends.
func (p *Provider) retire(ctx context.Context, prefix string) {
	envs := p.envs

	envs.mu.Lock()

	if envs.closed {
		envs.mu.Unlock()

		return
	}

	var gone []*environment

	for key, pool := range envs.idle {
		if strings.HasPrefix(key, prefix) {
			for _, e := range pool {
				e.stopTimer()

				delete(envs.byID, e.id)
				gone = append(gone, e)
			}

			delete(envs.idle, key)
		}
	}

	for _, e := range envs.byID {
		if strings.HasPrefix(e.key, prefix) {
			e.mu.Lock()
			e.retired = true
			e.mu.Unlock()
		}
	}

	if len(gone) == 0 {
		envs.mu.Unlock()

		return
	}

	envs.work.Add(1)
	envs.mu.Unlock()

	eng := p.engineIfConnected()
	detached := context.WithoutCancel(ctx)

	go func() {
		defer envs.work.Done()

		envs.removeAll(detached, eng, gone)
	}()
}

// removeAll removes the containers of envs, one at a time.
func (envs *environments) removeAll(ctx context.Context, eng Engine, gone []*environment) {
	for _, e := range gone {
		envs.remove(ctx, eng, e.name)
	}
}

// remove removes a container by name, apart from ctx's cancellation: the
// call that started it may have ended. A removal that fails is kept for
// Close to try again.
func (envs *environments) remove(ctx context.Context, eng Engine, name string) {
	if tryRemove(ctx, eng, name) {
		return
	}

	envs.mu.Lock()
	envs.leftover = append(envs.leftover, name)
	envs.mu.Unlock()
}

// tryRemove removes a container by name within removeTimeout, apart from
// ctx's cancellation, and reports whether it is gone. With no engine there is
// nothing to remove.
func tryRemove(ctx context.Context, eng Engine, name string) bool {
	if eng == nil {
		return true
	}

	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), removeTimeout)
	defer cancel()

	return eng.Remove(ctx, name) == nil
}

// goTracked runs fn on a goroutine that Close waits for, unless Close has
// begun, and reports whether it did.
func (envs *environments) goTracked(fn func()) bool {
	envs.mu.Lock()
	defer envs.mu.Unlock()

	if envs.closed {
		return false
	}

	envs.work.Go(fn)

	return true
}

// shutdown ends every wait for a container: an invocation waiting for its
// result answers at once instead of holding the gateway's drain.
func (envs *environments) shutdown() {
	envs.stop()
}

// onShutdown runs f at shutdown, on a goroutine of its own, unless the
// returned function is called first.
func (envs *environments) onShutdown(f func()) func() bool {
	return context.AfterFunc(envs.stopping, f)
}

// close removes every container, removeFanOut at a time, with those whose
// removal failed before, and waits, until ctx ends, for the starts, removals and
// Event invocations in flight, then tries once more the removals that failed
// meanwhile. Nothing starts after it: a start whose create answers after
// close removes its own container.
func (envs *environments) close(ctx context.Context, eng Engine) {
	envs.shutdown()

	envs.mu.Lock()
	envs.closed = true

	names := envs.leftover
	envs.leftover = nil

	for _, e := range envs.byID {
		e.stopTimer()

		names = append(names, e.name)
	}

	envs.byID = map[string]*environment{}
	envs.idle = map[string][]*environment{}
	envs.mu.Unlock()

	done := make(chan struct{})

	go func() {
		removeNow(ctx, eng, names)
		envs.work.Wait()

		envs.mu.Lock()
		late := envs.leftover
		envs.leftover = nil
		envs.mu.Unlock()

		removeNow(ctx, eng, late)
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
	}
}

// removeNow removes the containers names, removeFanOut at a time, within ctx.
func removeNow(ctx context.Context, eng Engine, names []string) {
	if eng == nil {
		return
	}

	var removing sync.WaitGroup

	// slots is a semaphore: each removal holds one until it answers, so it
	// fills by design and the loop waits for a free one.
	slots := make(chan struct{}, removeFanOut)

	for _, name := range names {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			removing.Wait()

			return
		}

		removing.Go(func() {
			defer func() { <-slots }()

			_ = eng.Remove(ctx, name)
		})
	}

	removing.Wait()
}
