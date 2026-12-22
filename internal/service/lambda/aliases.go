package lambda

import (
	"context"
	"maps"
	"strconv"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// functionAt finds the function t names, the caller holding s's lock.
func functionAt(s *State, t target) (*function, error) {
	fn := s.functions[t.name]
	if fn == nil {
		return nil, notFoundARN(functionARN(t.name, t.account, t.region))
	}

	return fn, nil
}

// weightValue is a weight as Python prints a float.
func weightValue(w float64) string {
	s := strconv.FormatFloat(w, 'f', -1, 64)
	for i := range len(s) {
		if s[i] == '.' {
			return s
		}
	}

	return s + ".0"
}

// checkRouting refuses AdditionalVersionWeights LocalStack refuses for an
// alias of target, a version of fn.
func checkRouting(fn *function, t target, to string, weights map[string]float64) error {
	if len(weights) > 1 {
		return invalidParameter("Number of items in AdditionalVersionWeights cannot be greater than 1")
	}

	for key, w := range weights {
		value := "1 validation error detected: Value '{" + key + "=" + weightValue(w) + "}' at " +
			"'routingConfig.additionalVersionWeights' failed to satisfy constraint: "

		switch {
		case w < 0 || w > 1:
			return validation(value + "Map value must satisfy constraint: [Member must have value less than or " +
				"equal to 1.0, Member must have value greater than or equal to 0.0, Member must not be null]")
		case key == to:
			return invalidParameter("Invalid function version " + to + ". Function version " + to +
				" is already included in routing configuration.")
		case to == latest:
			return lambdaapi.NewInvalidParameterValueException(
				"$LATEST is not supported for an alias pointing to more than 1 version")
		case !isVersion(key):
			return validation(value + "Map keys must satisfy constraint: [Member must have length less than or " +
				"equal to 1024, Member must have length greater than or equal to 1, Member must satisfy regular " +
				"expression pattern: [0-9]+]")
		case fn.Versions[key] == nil:
			return notFoundARN(qualifiedARN(t.name, key, t.account, t.region))
		}
	}

	return nil
}

// CreateAlias adds an alias pointing at a version of a function.
func (p *Provider) CreateAlias(
	ctx context.Context, in *lambdaapi.CreateAliasInput,
) (*lambdaapi.AliasConfiguration, error) {
	name := str(in.Name)
	if !isAlias(name) {
		return nil, validation("1 validation error detected: Value '" + name + "' at 'name' failed to satisfy " +
			"constraint: Member must satisfy regular expression pattern: (?!^[0-9]+$)([a-zA-Z0-9-_]+)")
	}

	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), nil)
	if err != nil {
		return nil, err
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	to := str(in.FunctionVersion)

	fn := s.functions[t.name]
	if fn == nil || fn.Versions[orLatest(to)] == nil {
		return nil, notFoundARN(arnOf(t.name, to, t.account, t.region))
	}

	if fn.Aliases[name] != nil {
		return nil, conflict("Alias already exists: " + functionARN(t.name, t.account, t.region) + ":" + name)
	}

	var weights map[string]float64

	if in.RoutingConfig != nil && len(in.RoutingConfig.AdditionalVersionWeights) > 0 {
		weights = in.RoutingConfig.AdditionalVersionWeights

		err = checkRouting(fn, t, orLatest(to), weights)
		if err != nil {
			return nil, err
		}
	}

	a := &alias{
		Name: name, FunctionVersion: to, Description: str(in.Description), Weights: maps.Clone(weights),
		RevisionID: newRevision(), Seq: s.next(),
	}
	fn.Aliases[name] = a

	return a.out(t.name, t.account, t.region), nil
}

// GetAlias answers an alias.
func (p *Provider) GetAlias(ctx context.Context, in *lambdaapi.GetAliasInput) (*lambdaapi.AliasConfiguration, error) {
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
	defer s.mu.RUnlock()

	fn, err := functionAt(s, t)
	if err != nil {
		return nil, err
	}

	a := fn.Aliases[str(in.Name)]
	if a == nil {
		return nil, notFound("Cannot find alias arn: " + qualifiedARN(t.name, str(in.Name), t.account, t.region))
	}

	return a.out(t.name, t.account, t.region), nil
}

// UpdateAlias changes an alias. Every update gives it a new revision, a
// change or not.
func (p *Provider) UpdateAlias(
	ctx context.Context, in *lambdaapi.UpdateAliasInput,
) (*lambdaapi.AliasConfiguration, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), nil)
	if err != nil {
		return nil, err
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn, err := functionAt(s, t)
	if err != nil {
		return nil, err
	}

	name := str(in.Name)

	old := fn.Aliases[name]
	if old == nil {
		return nil, notFound("Alias not found: " + qualifiedARN(t.name, name, t.account, t.region))
	}

	if str(in.RevisionId) != "" && *in.RevisionId != old.RevisionID {
		return nil, preconditionFailed()
	}

	a := *old

	err = a.update(fn, t, in)
	if err != nil {
		return nil, err
	}

	fn.Aliases[name] = &a
	p.moveProvisioned(ctx, s, t, fn, name, old.FunctionVersion)

	return a.out(t.name, t.account, t.region), nil
}

// update sets what an UpdateAlias request changes of a, an alias of fn, and
// gives it a new revision.
func (a *alias) update(fn *function, t target, in *lambdaapi.UpdateAliasInput) error {
	if in.FunctionVersion != nil {
		a.FunctionVersion = *in.FunctionVersion
	}

	if in.Description != nil {
		a.Description = *in.Description
	}

	if in.RoutingConfig != nil {
		a.Weights = nil

		if w := in.RoutingConfig.AdditionalVersionWeights; len(w) > 0 {
			err := checkRouting(fn, t, orLatest(a.FunctionVersion), w)
			if err != nil {
				return err
			}

			a.Weights = maps.Clone(w)
		}
	}

	a.RevisionID = newRevision()

	return nil
}

// DeleteAlias removes an alias. A missing one is no error.
func (p *Provider) DeleteAlias(
	ctx context.Context, in *lambdaapi.DeleteAliasInput,
) (*lambdaapi.DeleteAliasOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), nil)
	if err != nil {
		return nil, err
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn, err := functionAt(s, t)
	if err != nil {
		return nil, err
	}

	if _, ok := fn.Provisioned[str(in.Name)]; ok {
		p.retireProvisioned(ctx, target{name: t.name, qualifier: str(in.Name), account: t.account, region: t.region}, fn)
	}

	delete(fn.Aliases, str(in.Name))
	// The alias's URL and provisioned concurrency go with it, as LocalStack's
	// delete_alias removes them.
	if u := fn.URLs[str(in.Name)]; u != nil {
		p.urls.remove(t.account, t.region, u)
		delete(fn.URLs, str(in.Name))
	}

	s.realloc(fn, func() { delete(fn.Provisioned, str(in.Name)) })

	return &lambdaapi.DeleteAliasOutput{}, nil
}

// ListAliases answers a function's aliases, those of one version with
// FunctionVersion.
func (p *Provider) ListAliases(
	ctx context.Context, in *lambdaapi.ListAliasesInput,
) (*lambdaapi.ListAliasesOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkMaxItems(in.MaxItems)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), nil)
	if err != nil {
		return nil, err
	}

	s := p.stateAt(t.account, t.region)
	s.mu.RLock()

	fn, err := functionAt(s, t)
	if err != nil {
		s.mu.RUnlock()

		return nil, err
	}

	items := []lambdaapi.AliasConfiguration{}

	for _, a := range fn.orderedAliases() {
		if in.FunctionVersion == nil || a.FunctionVersion == *in.FunctionVersion {
			items = append(items, *a.out(t.name, t.account, t.region))
		}
	}

	s.mu.RUnlock()

	shown, next := page(items, func(a lambdaapi.AliasConfiguration) string { return *a.AliasArn },
		in.Marker, in.MaxItems)

	return &lambdaapi.ListAliasesOutput{Aliases: shown, NextMarker: next}, nil
}
