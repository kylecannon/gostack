package lambda

import (
	"context"
	"strconv"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// The account's concurrency, as LocalStack's limits set it: 1000 executions,
// of which reserved concurrency may leave no fewer than 100 unreserved.
const (
	concurrentExecutions = 1000
	minimumUnreserved    = 100
)

// PutFunctionConcurrency reserves concurrency for a function. gostack keeps
// the reservation and reports it; an asynchronous invocation of a function
// reserved none fails at once, as LocalStack's does.
func (p *Provider) PutFunctionConcurrency(
	ctx context.Context, in *lambdaapi.PutFunctionConcurrencyInput,
) (*lambdaapi.PutFunctionConcurrencyOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), nil)
	if err != nil {
		return nil, err
	}

	if t.qualifier != "" {
		return nil, invalidParameter("This operation is permitted on Lambda functions only. Aliases and " +
			"versions do not support this operation. Please specify either a function name or an unqualified " +
			"function ARN.")
	}

	reserved := int32(0)
	if in.ReservedConcurrentExecutions != nil {
		reserved = *in.ReservedConcurrentExecutions
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn := s.functions[t.name]
	if fn == nil {
		return nil, notFoundARN(qualifiedARN(t.name, latest, t.account, t.region))
	}

	unreserved := int32(concurrentExecutions)

	for _, other := range s.functions {
		if other.Reserved != nil {
			unreserved -= *other.Reserved
		}
	}

	existing := int32(0)
	if fn.Reserved != nil {
		existing = *fn.Reserved
	}

	if unreserved-reserved+existing < minimumUnreserved {
		return nil, invalidParameter("Specified ReservedConcurrentExecutions for function decreases account's " +
			"UnreservedConcurrentExecution below its minimum value of [" + strconv.Itoa(minimumUnreserved) + "].")
	}

	fn.Reserved = new(reserved)

	return &lambdaapi.PutFunctionConcurrencyOutput{ReservedConcurrentExecutions: new(reserved)}, nil
}

// GetFunctionConcurrency answers the concurrency reserved for a function,
// nothing when none is.
func (p *Provider) GetFunctionConcurrency(
	ctx context.Context, in *lambdaapi.GetFunctionConcurrencyInput,
) (*lambdaapi.GetFunctionConcurrencyOutput, error) {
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

	out := &lambdaapi.GetFunctionConcurrencyOutput{}
	if fn.Reserved != nil {
		out.ReservedConcurrentExecutions = new(*fn.Reserved)
	}

	return out, nil
}

// DeleteFunctionConcurrency removes a function's reservation.
func (p *Provider) DeleteFunctionConcurrency(
	ctx context.Context, in *lambdaapi.DeleteFunctionConcurrencyInput,
) (*lambdaapi.DeleteFunctionConcurrencyOutput, error) {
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

	fn.Reserved = nil

	return &lambdaapi.DeleteFunctionConcurrencyOutput{}, nil
}

// reservedNone reports whether the function t names reserved no
// concurrency at all.
func (p *Provider) reservedNone(t target) bool {
	s := p.stateAt(t.account, t.region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	fn := s.functions[t.name]

	return fn != nil && fn.Reserved != nil && *fn.Reserved == 0
}
