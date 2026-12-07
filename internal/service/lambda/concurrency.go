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

// PutFunctionConcurrency reserves concurrency for a function. Invocations
// beyond it answer 429 (lease); an asynchronous invocation of a function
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

	existing := int32(0)
	if fn.Reserved != nil {
		existing = *fn.Reserved
	}

	if s.unreserved()-reserved+existing < minimumUnreserved {
		return nil, invalidParameter("Specified ReservedConcurrentExecutions for function decreases account's " +
			"UnreservedConcurrentExecution below its minimum value of [" + strconv.Itoa(minimumUnreserved) + "].")
	}

	if provisioned := fn.provisionedSum(); provisioned > reserved {
		return nil, invalidParameterNoType(" ReservedConcurrentExecutions  " + strconv.Itoa(int(reserved)) +
			" should not be lower than function's total provisioned concurrency [" +
			strconv.Itoa(int(provisioned)) + "].")
	}

	s.realloc(fn, func() { fn.Reserved = new(reserved) })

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

// unreserved is the account's unreserved concurrency in the State, as
// LocalStack's get_account_settings counts it: every function's reservation
// and every provisioned concurrency config taken from the limit. The caller
// holds the State's lock.
func (s *State) unreserved() int32 {
	unreserved := int32(concurrentExecutions)

	for _, fn := range s.functions {
		if fn.Reserved != nil {
			unreserved -= *fn.Reserved
		}

		unreserved -= fn.provisionedSum()
	}

	return unreserved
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

	s.realloc(fn, func() { fn.Reserved = nil })

	return &lambdaapi.DeleteFunctionConcurrencyOutput{}, nil
}
