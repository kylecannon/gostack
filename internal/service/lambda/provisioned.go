package lambda

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"sync"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// The status of a provisioned concurrency config.
const (
	provisionInProgress = "IN_PROGRESS"
	provisionReady      = "READY"
	provisionFailed     = "FAILED"
)

// provisioned is a provisioned concurrency config of a version or an alias.
// It is a value: a change stores a new one, so a snapshot's copy of the map
// is its own.
type provisioned struct {
	Requested    int32  `json:"requested"`
	LastModified string `json:"lastModified"`
	// status, reason and allocated are how far its environments have
	// started; status empty is READY with every one, as after a restart.
	status, reason string
	allocated      int32
	// gen tells this put apart from a later one of the same qualifier.
	gen uint64
}

// ready reports whether invocations may run on the config's environments.
func (c provisioned) ready() bool {
	return c.status == "" || c.status == provisionReady
}

// progress is the config's status, StatusReason and allocated executions.
func (c provisioned) progress() (string, *string, int32) {
	if c.status == "" {
		return provisionReady, nil, c.Requested
	}

	return c.status, opt(c.reason), c.allocated
}

// provisionedFor is the provisioned concurrency config invocations of the
// version qualifier run on: the version's own, or that of the first alias,
// in the order they were created, that routes to it, as LocalStack's
// get_invocation_lease picks it, with the qualifier it is under.
func (f *function) provisionedFor(qualifier string) (provisioned, string, bool) {
	if c, ok := f.Provisioned[qualifier]; ok {
		return c, qualifier, true
	}

	// The aliases are sorted only when one may hold a config.
	if len(f.Provisioned) == 0 {
		return provisioned{}, "", false
	}

	for _, a := range f.orderedAliases() {
		if a.FunctionVersion == qualifier {
			c, ok := f.Provisioned[a.Name]

			return c, a.Name, ok
		}
	}

	return provisioned{}, "", false
}

// provisionedSum is the concurrency every config of the function provisions.
func (f *function) provisionedSum() int32 {
	var sum int32
	for _, c := range f.Provisioned {
		sum += c.Requested
	}

	return sum
}

// provisionedTarget checks the qualifier of a provisioned concurrency call as
// LocalStack's _get_provisioned_config does: an alias or a version of a
// function there. The caller holds the State's lock.
func provisionedTarget(s *State, t target) (*function, error) {
	fn := s.functions[t.name]

	if isAlias(t.qualifier) {
		if fn == nil || fn.Aliases[t.qualifier] == nil {
			return nil, notFound("Cannot find alias arn: " + qualifiedARN(t.name, t.qualifier, t.account, t.region))
		}
	} else if fn == nil || fn.Versions[t.qualifier] == nil {
		return nil, notFoundARN(qualifiedARN(t.name, t.qualifier, t.account, t.region))
	}

	return fn, nil
}

// errProvisionLatest is the answer to a Get or Delete of $LATEST's config.
func errProvisionLatest() error {
	return invalidParameter("The function resource provided must be an alias or a published version.")
}

// PutProvisionedConcurrencyConfig provisions concurrency for a version or an
// alias, as LocalStack does: the config answers IN_PROGRESS while its
// environments start with AWS_LAMBDA_INITIALIZATION_TYPE
// provisioned-concurrency, then READY, or FAILED when one fails to start.
//
//nolint:cyclop,funlen // LocalStack's checks, in its order
func (p *Provider) PutProvisionedConcurrencyConfig(
	ctx context.Context, in *lambdaapi.PutProvisionedConcurrencyConfigInput,
) (*lambdaapi.PutProvisionedConcurrencyConfigOutput, error) {
	n := int32(0)
	if in.ProvisionedConcurrentExecutions != nil {
		n = *in.ProvisionedConcurrentExecutions
	}

	if n <= 0 {
		return nil, validation("1 validation error detected: Value '" + strconv.Itoa(int(n)) +
			"' at 'provisionedConcurrentExecutions' failed to satisfy constraint: Member must have value " +
			"greater than or equal to 1")
	}

	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), in.Qualifier)
	if err != nil {
		return nil, err
	}

	if orLatest(t.qualifier) == latest {
		return nil, invalidParameter("Provisioned Concurrency Configs cannot be applied to unpublished function versions.")
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn, err := provisionedTarget(s, t)
	if err != nil {
		return nil, err
	}

	other := fn.provisionedSum() - fn.Provisioned[t.qualifier].Requested
	if fn.Reserved != nil && *fn.Reserved < other+n {
		return nil, invalidParameter("Requested Provisioned Concurrency should not be greater than the " +
			"reservedConcurrentExecution for function")
	}

	if n > concurrentExecutions {
		return nil, invalidParameterNoType("Specified ConcurrentExecutions for function is greater than account's " +
			"unreserved concurrency [" + strconv.Itoa(concurrentExecutions) + "].")
	}

	if s.unreserved()-n < minimumUnreserved {
		return nil, invalidParameterNoType("Specified ConcurrentExecutions for function decreases account's " +
			"UnreservedConcurrentExecution below its minimum value of [" + strconv.Itoa(minimumUnreserved) + "].")
	}

	version := t.qualifier

	if isAlias(t.qualifier) {
		version = fn.Aliases[t.qualifier].FunctionVersion
		if _, ok := fn.Provisioned[version]; ok {
			return nil, conflict("Alias can't be used for Provisioned Concurrency configuration on an already " +
				"Provisioned version")
		}
	} else {
		for _, a := range fn.Aliases {
			if _, ok := fn.Provisioned[a.Name]; ok && a.FunctionVersion == t.qualifier {
				return nil, conflict("Version is pointed by a Provisioned Concurrency alias")
			}
		}
	}

	// An alias whose version was deleted has nothing to provision: a config
	// on it would stay IN_PROGRESS and count against the account for good.
	v := fn.Versions[version]
	if v == nil {
		return nil, notFoundARN(qualifiedARN(t.name, version, t.account, t.region))
	}

	if fn.Provisioned == nil {
		fn.Provisioned = map[string]provisioned{}
	}

	// A config put again starts its environments anew.
	if _, ok := fn.Provisioned[t.qualifier]; ok {
		p.retireProvisioned(ctx, t, fn)
	}

	config := provisioned{
		Requested: n, LastModified: p.date(), status: provisionInProgress, gen: p.gen.Add(1),
	}
	s.realloc(fn, func() { fn.Provisioned[t.qualifier] = config })

	p.provision(s, specFrom(t, fn, v), t.qualifier, config.gen, int(n)) //nolint:contextcheck // it outlives the call

	return &lambdaapi.PutProvisionedConcurrencyConfigOutput{
		RequestedProvisionedConcurrentExecutions: new(n), AvailableProvisionedConcurrentExecutions: new(int32(0)),
		AllocatedProvisionedConcurrentExecutions: new(int32(0)), Status: new(provisionInProgress),
		LastModified: new(config.LastModified),
	}, nil
}

// invalidParameterNoType is InvalidParameterValueException without Type, as
// LocalStack raises the account limits.
func invalidParameterNoType(msg string) error {
	return (&lambdaapi.InvalidParameterValueException{}).Err(msg)
}

// provision starts n environments of spec's version on provisioned
// concurrency, on a goroutine Close waits for, and records in the config gen
// of qualifier how many started. Each one waits idle, with no keep-alive,
// until the config is deleted or put again. The caller holds the State's
// lock, which the goroutine takes only once every start has ended. It writes
// in s, as a transition does. A Restore or a reset meanwhile refills or
// empties the same s, never replaces it, and no config they leave there has
// this gen (a restored one has none), so the checks below drop the write, as
// they drop it after a later put or move of the config.
func (p *Provider) provision(s *State, spec *runSpec, qualifier string, gen uint64, n int) {
	spec.provisioned, spec.config, spec.configGen = true, qualifier, gen

	p.envs.goTracked(func() {
		ctx := context.Background()

		started := 0

		eng, h, err := p.engineAndHost(ctx)
		if err == nil {
			started = p.startProvisioned(ctx, eng, h, spec, n)
		} else {
			slog.Debug("Lambda could not reach the container engine to provision", "function", spec.name, "error", err)
		}

		s.mu.Lock()
		defer s.mu.Unlock()

		fn := s.functions[spec.name]
		if fn == nil {
			return
		}

		c, ok := fn.Provisioned[qualifier]
		if !ok || c.gen != gen {
			return
		}

		c.allocated = int32(started)
		c.status = provisionReady

		if started < n {
			c.status, c.reason = provisionFailed, "FUNCTION_ERROR_INIT_FAILURE"
		}

		fn.Provisioned[qualifier] = c
	})
}

// startProvisioned starts n environments of spec at once, leaves each idle,
// and answers how many started.
func (p *Provider) startProvisioned(ctx context.Context, eng Engine, h host, spec *runSpec, n int) int {
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		started int
		envs    []*environment
	)

	for range n {
		wg.Go(func() {
			e, err := p.acquire(ctx, eng, spec, h)
			if err != nil {
				slog.Debug("Lambda could not start a provisioned environment", "function", spec.name, "error", err)

				return
			}

			mu.Lock()
			started++
			envs = append(envs, e)
			mu.Unlock()
		})
	}

	wg.Wait()

	// Every environment is handed back only once all have started, so none
	// is taken twice.
	for _, e := range envs {
		p.release(ctx, eng, e, p.settings().KeepAlive)
	}

	return started
}

// GetProvisionedConcurrencyConfig answers the provisioned concurrency config
// of a version or an alias.
func (p *Provider) GetProvisionedConcurrencyConfig(
	ctx context.Context, in *lambdaapi.GetProvisionedConcurrencyConfigInput,
) (*lambdaapi.GetProvisionedConcurrencyConfigOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), in.Qualifier)
	if err != nil {
		return nil, err
	}

	if orLatest(t.qualifier) == latest {
		return nil, errProvisionLatest()
	}

	s := p.stateAt(t.account, t.region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	fn, err := provisionedTarget(s, t)
	if err != nil {
		return nil, err
	}

	config, ok := fn.Provisioned[t.qualifier]
	if !ok {
		return nil, (&lambdaapi.ProvisionedConcurrencyConfigNotFoundException{Type: user()}).Err(
			"No Provisioned Concurrency Config found for this function")
	}

	status, reason, allocated := config.progress()

	return &lambdaapi.GetProvisionedConcurrencyConfigOutput{
		RequestedProvisionedConcurrentExecutions: new(config.Requested),
		AvailableProvisionedConcurrentExecutions: new(allocated), AllocatedProvisionedConcurrentExecutions: new(allocated),
		Status: new(status), StatusReason: reason, LastModified: new(config.LastModified),
	}, nil
}

// ListProvisionedConcurrencyConfigs answers a function's provisioned
// concurrency configs, each under the ARN of its version or alias.
func (p *Provider) ListProvisionedConcurrencyConfigs(
	ctx context.Context, in *lambdaapi.ListProvisionedConcurrencyConfigsInput,
) (*lambdaapi.ListProvisionedConcurrencyConfigsOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), nil)
	if err != nil {
		return nil, err
	}

	s := p.stateAt(t.account, t.region)

	s.mu.RLock()

	fn := s.functions[t.name]
	if fn == nil {
		s.mu.RUnlock()

		return nil, notFoundARN(functionARN(t.name, t.account, t.region))
	}

	items := make([]lambdaapi.ProvisionedConcurrencyConfigListItem, 0, len(fn.Provisioned))

	for _, qualifier := range slices.Sorted(maps.Keys(fn.Provisioned)) {
		config := fn.Provisioned[qualifier]
		status, reason, allocated := config.progress()
		items = append(items, lambdaapi.ProvisionedConcurrencyConfigListItem{
			FunctionArn:                              new(qualifiedARN(t.name, qualifier, t.account, t.region)),
			RequestedProvisionedConcurrentExecutions: new(config.Requested),
			AvailableProvisionedConcurrentExecutions: new(allocated),
			AllocatedProvisionedConcurrentExecutions: new(allocated),
			Status:                                   new(status), StatusReason: reason, LastModified: new(config.LastModified),
		})
	}

	s.mu.RUnlock()

	shown, next := page(items, func(i lambdaapi.ProvisionedConcurrencyConfigListItem) string { return *i.FunctionArn },
		in.Marker, atMost50(in.MaxItems))

	return &lambdaapi.ListProvisionedConcurrencyConfigsOutput{ProvisionedConcurrencyConfigs: shown, NextMarker: next}, nil
}

// DeleteProvisionedConcurrencyConfig removes the provisioned concurrency
// config of a version or an alias, and the idle environments it started. It
// answers alike whether there was one.
func (p *Provider) DeleteProvisionedConcurrencyConfig(
	ctx context.Context, in *lambdaapi.DeleteProvisionedConcurrencyConfigInput,
) (*lambdaapi.DeleteProvisionedConcurrencyConfigOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), in.Qualifier)
	if err != nil {
		return nil, err
	}

	if orLatest(t.qualifier) == latest {
		return nil, errProvisionLatest()
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn, err := provisionedTarget(s, t)
	if err != nil {
		return nil, err
	}

	if _, ok := fn.Provisioned[t.qualifier]; ok {
		s.realloc(fn, func() { delete(fn.Provisioned, t.qualifier) })
		p.retireProvisioned(ctx, t, fn)
	}

	return &lambdaapi.DeleteProvisionedConcurrencyConfigOutput{}, nil
}

// retireProvisioned retires the provisioned environments of the version t's
// qualifier names, or its alias routes to. The caller holds the State's lock.
func (p *Provider) retireProvisioned(ctx context.Context, t target, fn *function) {
	version := t.qualifier
	if a := fn.Aliases[t.qualifier]; a != nil {
		version = a.FunctionVersion
	}

	p.retireVersionProvisioned(ctx, t, version)
}

// retireVersionProvisioned retires the provisioned environments of version
// of t's function.
func (p *Provider) retireVersionProvisioned(ctx context.Context, t target, version string) {
	p.retire(ctx, functionKey(t.account, t.region, t.name)+version+"/"+provisionedKey)
}

// moveProvisioned follows the alias of fn, in s, that has a provisioned
// concurrency config to its new version, as LocalStack's update_alias does:
// the environments of from, the version it routed to, are retired and those
// of its new version start, the config IN_PROGRESS until they have. The
// caller holds the State's lock.
func (p *Provider) moveProvisioned(ctx context.Context, s *State, t target, fn *function, alias, from string) {
	config, ok := fn.Provisioned[alias]
	a := fn.Aliases[alias]

	if !ok || a == nil || a.FunctionVersion == from {
		return
	}

	p.retireVersionProvisioned(ctx, t, from)

	config.status, config.reason, config.allocated, config.gen = provisionInProgress, "", 0, p.gen.Add(1)
	fn.Provisioned[alias] = config

	if v := fn.Versions[a.FunctionVersion]; v != nil {
		at := target{name: t.name, qualifier: alias, account: t.account, region: t.region}
		spec := specFrom(at, fn, v)
		p.provision(s, spec, alias, config.gen, int(config.Requested)) //nolint:contextcheck // it outlives the call
	}
}
