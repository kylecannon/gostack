package lambda

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"github.com/kylecannon/gostack/internal/account"
	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// cscIDBytes is the random part of a code signing config's id: LocalStack's
// get_random_hex(17) is 17 hex digits, so 9 bytes give the 18 cut to 17.
const cscIDBytes = 9

// codeSigningConfig is a code signing configuration. gostack keeps it and
// answers it; nothing is checked against it, as in LocalStack.
type codeSigningConfig struct {
	ID                string                         `json:"id"`
	ARN               string                         `json:"arn"`
	Description       *string                        `json:"description,omitzero"`
	AllowedPublishers *lambdaapi.AllowedPublishers   `json:"allowedPublishers,omitzero"`
	Policies          *lambdaapi.CodeSigningPolicies `json:"policies,omitzero"`
	LastModified      string                         `json:"lastModified"`
	// Seq orders the configs of a State as they were created.
	Seq uint64 `json:"seq"`
}

// out is the CodeSigningConfig Lambda answers.
func (c *codeSigningConfig) out() lambdaapi.CodeSigningConfig {
	return lambdaapi.CodeSigningConfig{
		CodeSigningConfigId: new(c.ID), CodeSigningConfigArn: new(c.ARN), Description: c.Description,
		AllowedPublishers: c.AllowedPublishers, CodeSigningPolicies: c.Policies, LastModified: new(c.LastModified),
	}
}

// orderedCSCs is the State's code signing configs in the order they were
// created. The caller holds the lock.
func (s *State) orderedCSCs() []*codeSigningConfig {
	out := slices.Collect(maps.Values(s.cscs))
	slices.SortFunc(out, func(a, b *codeSigningConfig) int { return cmp.Compare(a.Seq, b.Seq) })

	return out
}

// cscNotFound is LocalStack's answer for a code signing config that is not
// there, which it raises without Type.
func cscNotFound(arn string) error {
	return lambdaapi.NewResourceNotFoundException("The Lambda code signing configuration " + arn +
		" can not be found.")
}

// CreateCodeSigningConfig stores a code signing configuration.
func (p *Provider) CreateCodeSigningConfig(
	ctx context.Context, in *lambdaapi.CreateCodeSigningConfigInput,
) (*lambdaapi.CreateCodeSigningConfigOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	id := "csc-" + randomHex(cscIDBytes)[:17]
	csc := &codeSigningConfig{
		ID: id, ARN: "arn:" + account.Partition(c.region) + ":lambda:" + c.region + ":" + c.account +
			":code-signing-config:" + id,
		Description: in.Description, AllowedPublishers: in.AllowedPublishers, Policies: in.CodeSigningPolicies,
		LastModified: p.date(),
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(c.account, c.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	csc.Seq = s.next()
	s.cscs[csc.ARN] = csc
	out := csc.out()

	return &lambdaapi.CreateCodeSigningConfigOutput{CodeSigningConfig: &out}, nil
}

// UpdateCodeSigningConfig changes the members of a code signing
// configuration that are given.
func (p *Provider) UpdateCodeSigningConfig(
	ctx context.Context, in *lambdaapi.UpdateCodeSigningConfigInput,
) (*lambdaapi.UpdateCodeSigningConfigOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(c.account, c.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	old := s.cscs[str(in.CodeSigningConfigArn)]
	if old == nil {
		return nil, cscNotFound(str(in.CodeSigningConfigArn))
	}

	csc := *old
	csc.LastModified = p.date()

	if in.AllowedPublishers != nil {
		csc.AllowedPublishers = in.AllowedPublishers
	}

	if in.CodeSigningPolicies != nil {
		csc.Policies = in.CodeSigningPolicies
	}

	if in.Description != nil {
		csc.Description = in.Description
	}

	s.cscs[csc.ARN] = &csc
	out := csc.out()

	return &lambdaapi.UpdateCodeSigningConfigOutput{CodeSigningConfig: &out}, nil
}

// GetCodeSigningConfig answers a code signing configuration.
func (p *Provider) GetCodeSigningConfig(
	ctx context.Context, in *lambdaapi.GetCodeSigningConfigInput,
) (*lambdaapi.GetCodeSigningConfigOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := p.stateAt(c.account, c.region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	csc := s.cscs[str(in.CodeSigningConfigArn)]
	if csc == nil {
		return nil, cscNotFound(str(in.CodeSigningConfigArn))
	}

	out := csc.out()

	return &lambdaapi.GetCodeSigningConfigOutput{CodeSigningConfig: &out}, nil
}

// DeleteCodeSigningConfig removes a code signing configuration. The
// functions that name it keep naming it, as in LocalStack.
func (p *Provider) DeleteCodeSigningConfig(
	ctx context.Context, in *lambdaapi.DeleteCodeSigningConfigInput,
) (*lambdaapi.DeleteCodeSigningConfigOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(c.account, c.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cscs[str(in.CodeSigningConfigArn)] == nil {
		return nil, cscNotFound(str(in.CodeSigningConfigArn))
	}

	delete(s.cscs, str(in.CodeSigningConfigArn))

	return &lambdaapi.DeleteCodeSigningConfigOutput{}, nil
}

// ListCodeSigningConfigs answers the code signing configurations in the
// order they were created.
func (p *Provider) ListCodeSigningConfigs(
	ctx context.Context, in *lambdaapi.ListCodeSigningConfigsInput,
) (*lambdaapi.ListCodeSigningConfigsOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkMaxItems(in.MaxItems)
	if err != nil {
		return nil, err
	}

	s := p.stateAt(c.account, c.region)

	s.mu.RLock()

	all := make([]lambdaapi.CodeSigningConfig, 0, len(s.cscs))
	for _, csc := range s.orderedCSCs() {
		all = append(all, csc.out())
	}

	s.mu.RUnlock()

	items, next := page(all, func(c lambdaapi.CodeSigningConfig) string { return str(c.CodeSigningConfigId) },
		in.Marker, in.MaxItems)

	return &lambdaapi.ListCodeSigningConfigsOutput{CodeSigningConfigs: items, NextMarker: next}, nil
}

// ListFunctionsByCodeSigningConfig answers the ARNs of the functions that
// name a code signing configuration.
func (p *Provider) ListFunctionsByCodeSigningConfig(
	ctx context.Context, in *lambdaapi.ListFunctionsByCodeSigningConfigInput,
) (*lambdaapi.ListFunctionsByCodeSigningConfigOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkMaxItems(in.MaxItems)
	if err != nil {
		return nil, err
	}

	arn := str(in.CodeSigningConfigArn)
	s := p.stateAt(c.account, c.region)

	s.mu.RLock()

	if s.cscs[arn] == nil {
		s.mu.RUnlock()

		return nil, cscNotFound(arn)
	}

	arns := []string{}

	for _, fn := range s.ordered() {
		if fn.CodeSigning == arn {
			arns = append(arns, functionARN(fn.Name, c.account, c.region))
		}
	}

	s.mu.RUnlock()

	items, next := page(arns, func(a string) string { return a }, in.Marker, in.MaxItems)

	return &lambdaapi.ListFunctionsByCodeSigningConfigOutput{FunctionArns: items, NextMarker: next}, nil
}

// PutFunctionCodeSigningConfig names a code signing configuration for a
// function.
func (p *Provider) PutFunctionCodeSigningConfig(
	ctx context.Context, in *lambdaapi.PutFunctionCodeSigningConfigInput,
) (*lambdaapi.PutFunctionCodeSigningConfigOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), nil)
	if err != nil {
		return nil, err
	}

	arn := str(in.CodeSigningConfigArn)

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cscs[arn] == nil {
		return nil, (&lambdaapi.CodeSigningConfigNotFoundException{Type: user()}).Err(
			"The code signing configuration cannot be found. Check that the provided configuration is not " +
				"deleted: " + arn + ".")
	}

	fn := s.functions[t.name]
	if fn == nil {
		return nil, notFoundARN(functionARN(t.name, t.account, t.region))
	}

	fn.CodeSigning = arn

	return &lambdaapi.PutFunctionCodeSigningConfigOutput{CodeSigningConfigArn: new(arn), FunctionName: new(t.name)}, nil
}

// GetFunctionCodeSigningConfig answers the code signing configuration a
// function names, nothing when it names none.
func (p *Provider) GetFunctionCodeSigningConfig(
	ctx context.Context, in *lambdaapi.GetFunctionCodeSigningConfigInput,
) (*lambdaapi.GetFunctionCodeSigningConfigOutput, error) {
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

	fn := s.functions[t.name]
	if fn == nil {
		return nil, notFoundARN(functionARN(t.name, t.account, t.region))
	}

	if fn.CodeSigning == "" {
		return &lambdaapi.GetFunctionCodeSigningConfigOutput{}, nil
	}

	return &lambdaapi.GetFunctionCodeSigningConfigOutput{
		CodeSigningConfigArn: new(fn.CodeSigning), FunctionName: new(t.name),
	}, nil
}

// DeleteFunctionCodeSigningConfig removes the code signing configuration a
// function names.
func (p *Provider) DeleteFunctionCodeSigningConfig(
	ctx context.Context, in *lambdaapi.DeleteFunctionCodeSigningConfigInput,
) (*lambdaapi.DeleteFunctionCodeSigningConfigOutput, error) {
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

	fn := s.functions[t.name]
	if fn == nil {
		return nil, notFoundARN(functionARN(t.name, t.account, t.region))
	}

	fn.CodeSigning = ""

	return &lambdaapi.DeleteFunctionCodeSigningConfigOutput{}, nil
}
