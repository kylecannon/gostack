package lambda

import (
	"cmp"
	"context"
	"maps"
	"regexp"
	"slices"
	"time"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/protocol"
)

// destinationCheck is LocalStack's DESTINATION_ARN_PATTERN, matched at the
// start, and destinationPattern is the pattern AWS prints when one fails it.
//
//nolint:lll // one pattern each
var destinationCheck = regexp.MustCompile(`^(?:$|arn:(aws[a-zA-Z0-9-]*):([a-zA-Z0-9\-])+:([a-z]{2}(-gov)?-[a-z]+-\d{1})?:(\d{12})?:(.*))`)

//nolint:lll // one pattern AWS prints whole
const destinationPattern = `$|kafka://([^.]([a-zA-Z0-9\-_.]{0,248}))|arn:(aws[a-zA-Z0-9-]*):([a-zA-Z0-9\-])+:((eusc-)?[a-z]{2}((-gov)|(-iso([a-z]?)))?-[a-z]+-\d{1})?:(\d{12})?:(.*)`

// destinationFunction is LocalStack's FULL_FN_ARN_PATTERN: the function a
// Lambda destination names.
var destinationFunction = regexp.MustCompile(`^arn:aws[a-zA-Z-]*:lambda:[^:]+:\d{12}:function:([^:]+)(?::.*)?$`)

// invokeConfig is a FunctionEventInvokeConfig: how an asynchronous
// invocation of one qualifier of a function retries, how old its event may
// grow, and where its result goes.
type invokeConfig struct {
	Qualifier string `json:"qualifier"`
	// Seq orders a function's configs as LocalStack lists them, by when
	// each was first put.
	Seq          uint64    `json:"seq"`
	MaxRetries   *int32    `json:"maximumRetryAttempts,omitzero"`
	MaxAge       *int32    `json:"maximumEventAgeInSeconds,omitzero"`
	OnSuccess    *string   `json:"onSuccess,omitzero"`
	OnFailure    *string   `json:"onFailure,omitzero"`
	LastModified time.Time `json:"lastModified"`
}

// out is the configuration as the API answers it.
func (ic *invokeConfig) out(name, accountID, region string) *lambdaapi.FunctionEventInvokeConfig {
	return &lambdaapi.FunctionEventInvokeConfig{
		LastModified:             &protocol.Time{Time: ic.LastModified},
		FunctionArn:              new(qualifiedARN(name, ic.Qualifier, accountID, region)),
		MaximumRetryAttempts:     ic.MaxRetries,
		MaximumEventAgeInSeconds: ic.MaxAge,
		DestinationConfig: &lambdaapi.DestinationConfig{
			OnSuccess: &lambdaapi.OnSuccess{Destination: ic.OnSuccess},
			OnFailure: &lambdaapi.OnFailure{Destination: ic.OnFailure},
		},
	}
}

// orderedInvokeConfigs is the function's configs in the order they were
// first put.
func (f *function) orderedInvokeConfigs() []*invokeConfig {
	out := slices.Collect(maps.Values(f.InvokeConfigs))
	slices.SortFunc(out, func(a, b *invokeConfig) int { return cmp.Compare(a.Seq, b.Seq) })

	return out
}

// noInvokeConfig is the error for a qualifier with no configuration.
func noInvokeConfig(t target) error {
	return notFound("The function " + qualifiedARN(t.name, t.qualifier, t.account, t.region) +
		" doesn't have an EventInvokeConfig")
}

// PutFunctionEventInvokeConfig sets, whole, how an asynchronous invocation of
// a function or one of its qualifiers is handled.
func (p *Provider) PutFunctionEventInvokeConfig(
	ctx context.Context, in *lambdaapi.PutFunctionEventInvokeConfigInput,
) (*lambdaapi.FunctionEventInvokeConfig, error) {
	if in.MaximumRetryAttempts == nil && in.MaximumEventAgeInSeconds == nil && in.DestinationConfig == nil {
		return nil, invalidParameter("You must specify at least one of error handling or destination setting.")
	}

	build := func(_ target, _ *invokeConfig) (*invokeConfig, error) {
		ic := &invokeConfig{MaxRetries: in.MaximumRetryAttempts, MaxAge: in.MaximumEventAgeInSeconds}
		if d := in.DestinationConfig; d != nil {
			if d.OnSuccess != nil {
				ic.OnSuccess = d.OnSuccess.Destination
			}

			if d.OnFailure != nil {
				ic.OnFailure = d.OnFailure.Destination
			}
		}

		return ic, nil
	}

	return p.setInvokeConfig(ctx, str(in.FunctionName), in.Qualifier, build, in.DestinationConfig)
}

// UpdateFunctionEventInvokeConfig changes the members of a configuration the
// call gives and keeps the rest.
func (p *Provider) UpdateFunctionEventInvokeConfig(
	ctx context.Context, in *lambdaapi.UpdateFunctionEventInvokeConfigInput,
) (*lambdaapi.FunctionEventInvokeConfig, error) {
	if in.MaximumRetryAttempts == nil && in.MaximumEventAgeInSeconds == nil && in.DestinationConfig == nil {
		return nil, invalidParameter("You must specify at least one of error handling or destination setting.")
	}

	build := func(t target, old *invokeConfig) (*invokeConfig, error) {
		if old == nil {
			return nil, noInvokeConfig(t)
		}

		ic := *old
		ic.MaxRetries = cmp.Or(in.MaximumRetryAttempts, old.MaxRetries)
		ic.MaxAge = cmp.Or(in.MaximumEventAgeInSeconds, old.MaxAge)

		if d := in.DestinationConfig; d != nil {
			ic.OnSuccess, ic.OnFailure = nil, nil

			if d.OnSuccess != nil {
				ic.OnSuccess = d.OnSuccess.Destination
			}

			if d.OnFailure != nil {
				ic.OnFailure = d.OnFailure.Destination
			}
		}

		return &ic, nil
	}

	return p.setInvokeConfig(ctx, str(in.FunctionName), in.Qualifier, build, in.DestinationConfig)
}

// setInvokeConfig resolves the qualifier a Put or an Update names, checks its
// destinations and stores what build makes of the configuration there, nil
// when there is none.
func (p *Provider) setInvokeConfig(
	ctx context.Context, functionName string, qualifier *string,
	build func(t target, old *invokeConfig) (*invokeConfig, error), destinations *lambdaapi.DestinationConfig,
) (*lambdaapi.FunctionEventInvokeConfig, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(functionName, qualifier)
	if err != nil {
		return nil, err
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn := s.functions[t.name]
	if fn == nil || (t.qualifier != "" && fn.Aliases[t.qualifier] == nil && fn.Versions[t.qualifier] == nil) {
		return nil, notFound("The function doesn't exist.")
	}

	t.qualifier = orLatest(t.qualifier)

	old := fn.InvokeConfigs[t.qualifier]

	ic, err := build(t, old)
	if err != nil {
		return nil, err
	}

	if destinations != nil {
		err = checkDestinations(s, t.name, destinations)
		if err != nil {
			return nil, err
		}
	}

	ic.Qualifier, ic.LastModified = t.qualifier, p.now().Truncate(time.Millisecond)

	ic.Seq = s.next()
	if old != nil {
		ic.Seq = old.Seq
	}

	if fn.InvokeConfigs == nil {
		fn.InvokeConfigs = map[string]*invokeConfig{}
	}

	fn.InvokeConfigs[t.qualifier] = ic

	return ic.out(t.name, t.account, t.region), nil
}

// checkDestinations checks a DestinationConfig as LocalStack's
// _validate_destination_config does. The caller holds s's lock.
func checkDestinations(s *State, functionName string, d *lambdaapi.DestinationConfig) error {
	var success, failure string
	if d.OnSuccess != nil {
		success = str(d.OnSuccess.Destination)
	}

	if d.OnFailure != nil {
		failure = str(d.OnFailure.Destination)
	}

	valid := true

	for _, arn := range []string{failure, success} {
		if arn == "" {
			continue
		}

		ok, err := checkDestination(s, functionName, arn)
		if err != nil {
			return err
		}

		valid = valid && ok
	}

	if valid {
		return nil
	}

	onSuccess, onFailure := jsonNull, jsonNull
	if success != "" {
		onSuccess = "OnSuccess(destination=" + success + ")"
	}

	if failure != "" {
		onFailure = "OnFailure(destination=" + failure + ")"
	}

	return invalidParameter("The provided destination config DestinationConfig(onSuccess=" + onSuccess +
		", onFailure=" + onFailure + ") is invalid.")
}

// checkDestination checks one destination ARN. It reports false for a
// service Lambda cannot send to.
func checkDestination(s *State, functionName, arn string) (bool, error) {
	if !destinationCheck.MatchString(arn) {
		return false, validation("1 validation error detected: Value '" + arn +
			"' at 'destinationConfig.onFailure.destination' failed to satisfy constraint: " +
			"Member must satisfy regular expression pattern: " + destinationPattern)
	}

	switch arnPart(arn, arnServicePart) {
	case destinationLambda:
		m := destinationFunction.FindStringSubmatch(arn)
		if m == nil {
			return true, nil
		}

		if s.functions[m[1]] == nil {
			return false, invalidParameter("The destination ARN " + arn + " is invalid.")
		}

		if m[1] == functionName {
			return false, invalidParameter("You can't specify the function as a destination for itself.")
		}

		return true, nil
	case destinationSNS, destinationSQS, "events":
		return true, nil
	default:
		return false, nil
	}
}

// GetFunctionEventInvokeConfig answers the configuration of a qualifier.
func (p *Provider) GetFunctionEventInvokeConfig(
	ctx context.Context, in *lambdaapi.GetFunctionEventInvokeConfigInput,
) (*lambdaapi.FunctionEventInvokeConfig, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), in.Qualifier)
	if err != nil {
		return nil, err
	}

	t.qualifier = orLatest(t.qualifier)
	s := p.stateAt(t.account, t.region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	fn := s.functions[t.name]
	if fn == nil || fn.InvokeConfigs[t.qualifier] == nil {
		return nil, noInvokeConfig(t)
	}

	return fn.InvokeConfigs[t.qualifier].out(t.name, t.account, t.region), nil
}

// ListFunctionEventInvokeConfigs answers a function's configurations in the
// order they were first put.
func (p *Provider) ListFunctionEventInvokeConfigs(
	ctx context.Context, in *lambdaapi.ListFunctionEventInvokeConfigsInput,
) (*lambdaapi.ListFunctionEventInvokeConfigsOutput, error) {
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

		return nil, notFound("The function doesn't exist.")
	}

	items := make([]lambdaapi.FunctionEventInvokeConfig, 0, len(fn.InvokeConfigs))
	for _, ic := range fn.orderedInvokeConfigs() {
		items = append(items, *ic.out(t.name, t.account, t.region))
	}

	s.mu.RUnlock()

	shown, next := page(items, func(ic lambdaapi.FunctionEventInvokeConfig) string { return str(ic.FunctionArn) },
		in.Marker, in.MaxItems)

	return &lambdaapi.ListFunctionEventInvokeConfigsOutput{FunctionEventInvokeConfigs: shown, NextMarker: next}, nil
}

// DeleteFunctionEventInvokeConfig removes the configuration of a qualifier.
func (p *Provider) DeleteFunctionEventInvokeConfig(
	ctx context.Context, in *lambdaapi.DeleteFunctionEventInvokeConfigInput,
) (*lambdaapi.DeleteFunctionEventInvokeConfigOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), in.Qualifier)
	if err != nil {
		return nil, err
	}

	t.qualifier = orLatest(t.qualifier)

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn := s.functions[t.name]
	if fn == nil || fn.InvokeConfigs[t.qualifier] == nil {
		return nil, noInvokeConfig(t)
	}

	delete(fn.InvokeConfigs, t.qualifier)

	return &lambdaapi.DeleteFunctionEventInvokeConfigOutput{}, nil
}

// invokeSettings is what an asynchronous invocation of a qualifier reads at
// each attempt: its configuration, nil when it has none, and the dead-letter
// queue of the version that ran.
func (p *Provider) invokeSettings(t target, executed string) (*invokeConfig, string) {
	s := p.stateAt(t.account, t.region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	fn := s.functions[t.name]
	if fn == nil {
		return nil, ""
	}

	var ic *invokeConfig
	if found := fn.InvokeConfigs[orLatest(t.qualifier)]; found != nil {
		copied := *found
		ic = &copied
	}

	dlq := ""
	if v := fn.Versions[executed]; v != nil {
		dlq = v.DeadLetterARN
	}

	return ic, dlq
}
