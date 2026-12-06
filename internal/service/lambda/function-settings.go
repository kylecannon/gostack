package lambda

import (
	"cmp"
	"context"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// The account's code size limits, LocalStack's LAMBDA_LIMITS_* defaults: 75
// GiB of code, and 50 MiB zipped and 250 MiB unzipped in one function.
const (
	limitTotalCodeSize    int64 = 80_530_636_800
	limitCodeSizeZipped   int64 = 52_428_800
	limitCodeSizeUnzipped int64 = 262_144_000
)

// The values of RecursiveLoop.
const (
	recursionTerminate = "Terminate"
	recursionAllow     = "Allow"
)

// runtimeUpdateAuto is the UpdateRuntimeOn of a version none was put for.
const runtimeUpdateAuto = "Auto"

// runtimeManagement is the runtime management configuration put for one
// qualifier of a function.
type runtimeManagement struct {
	UpdateRuntimeOn   string `json:"updateRuntimeOn"`
	RuntimeVersionARN string `json:"runtimeVersionArn,omitzero"`
}

// GetAccountSettings answers the account's limits and what its functions and
// layers in the region use, as LocalStack counts it: every zip version's
// package and every layer version's, and the concurrency reserved and
// provisioned taken from the unreserved executions.
func (p *Provider) GetAccountSettings(
	ctx context.Context, _ *lambdaapi.GetAccountSettingsInput,
) (*lambdaapi.GetAccountSettingsOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := p.stateAt(c.account, c.region)

	s.mu.RLock()

	var codeSize, reserved int64

	for _, fn := range s.functions {
		for _, v := range fn.Versions {
			if v.Code != nil {
				codeSize += v.Code.Size
			}
		}

		if fn.Reserved != nil {
			reserved += int64(*fn.Reserved)
		}
	}

	for _, l := range s.layers {
		for _, lv := range l.Versions {
			codeSize += lv.Code.Size
		}
	}

	count := int64(len(s.functions))

	s.mu.RUnlock()

	return &lambdaapi.GetAccountSettingsOutput{
		AccountLimit: &lambdaapi.AccountLimit{
			TotalCodeSize: new(limitTotalCodeSize), CodeSizeZipped: new(limitCodeSizeZipped),
			CodeSizeUnzipped: new(limitCodeSizeUnzipped), ConcurrentExecutions: new(int32(concurrentExecutions)),
			UnreservedConcurrentExecutions: new(int32(concurrentExecutions - reserved)),
		},
		AccountUsage: &lambdaapi.AccountUsage{TotalCodeSize: new(codeSize), FunctionCount: new(count)},
	}, nil
}

// PutFunctionRecursionConfig sets what Lambda does with a recursive loop the
// function is in. gostack keeps it and detects no loop, as LocalStack.
func (p *Provider) PutFunctionRecursionConfig(
	ctx context.Context, in *lambdaapi.PutFunctionRecursionConfigInput,
) (*lambdaapi.PutFunctionRecursionConfigOutput, error) {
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

	loop := str(in.RecursiveLoop)
	if loop != recursionTerminate && loop != recursionAllow {
		return nil, validation("1 validation error detected: Value '" + loop + "' at 'recursiveLoop' failed to " +
			"satisfy constraint: Member must satisfy enum value set: [Terminate, Allow]")
	}

	fn.Recursion = loop

	return &lambdaapi.PutFunctionRecursionConfigOutput{RecursiveLoop: new(loop)}, nil
}

// GetFunctionRecursionConfig answers the function's RecursiveLoop,
// Terminate when none was put.
func (p *Provider) GetFunctionRecursionConfig(
	ctx context.Context, in *lambdaapi.GetFunctionRecursionConfigInput,
) (*lambdaapi.GetFunctionRecursionConfigOutput, error) {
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

	return &lambdaapi.GetFunctionRecursionConfigOutput{RecursiveLoop: new(cmp.Or(fn.Recursion, recursionTerminate))}, nil
}

// PutRuntimeManagementConfig sets when a version's runtime is updated.
// gostack keeps it; the runtime image is the one the runtime names whatever
// it says. LocalStack Community does not serve the operation.
func (p *Provider) PutRuntimeManagementConfig(
	ctx context.Context, in *lambdaapi.PutRuntimeManagementConfigInput,
) (*lambdaapi.PutRuntimeManagementConfigOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), in.Qualifier)
	if err != nil {
		return nil, err
	}

	on := str(in.UpdateRuntimeOn)

	switch on {
	case runtimeUpdateAuto, "FunctionUpdate", "Manual":
	default:
		return nil, validation("1 validation error detected: Value '" + on + "' at 'updateRuntimeOn' failed to " +
			"satisfy constraint: Member must satisfy enum value set: [Auto, Manual, FunctionUpdate]")
	}

	if (on == "Manual") != (str(in.RuntimeVersionArn) != "") {
		return nil, invalidParameter("RuntimeVersionArn must be given when UpdateRuntimeOn is Manual, " +
			"and only then.")
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn := s.functions[t.name]
	if fn == nil || fn.Versions[orLatest(t.qualifier)] == nil {
		return nil, notFoundARN(qualifiedARN(t.name, t.qualifier, t.account, t.region))
	}

	if fn.Runtimes == nil {
		fn.Runtimes = map[string]*runtimeManagement{}
	}

	fn.Runtimes[orLatest(t.qualifier)] = &runtimeManagement{
		UpdateRuntimeOn: on, RuntimeVersionARN: str(in.RuntimeVersionArn),
	}

	return &lambdaapi.PutRuntimeManagementConfigOutput{
		UpdateRuntimeOn: new(on), FunctionArn: new(qualifiedARN(t.name, t.qualifier, t.account, t.region)),
		RuntimeVersionArn: opt(str(in.RuntimeVersionArn)),
	}, nil
}

// GetRuntimeManagementConfig answers when a version's runtime is updated,
// Auto when nothing was put for it.
func (p *Provider) GetRuntimeManagementConfig(
	ctx context.Context, in *lambdaapi.GetRuntimeManagementConfigInput,
) (*lambdaapi.GetRuntimeManagementConfigOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), in.Qualifier)
	if err != nil {
		return nil, err
	}

	s := p.stateAt(t.account, t.region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	fn := s.functions[t.name]
	if fn == nil || fn.Versions[orLatest(t.qualifier)] == nil {
		return nil, notFoundARN(qualifiedARN(t.name, t.qualifier, t.account, t.region))
	}

	rm := fn.Runtimes[orLatest(t.qualifier)]
	if rm == nil {
		rm = &runtimeManagement{UpdateRuntimeOn: runtimeUpdateAuto}
	}

	return &lambdaapi.GetRuntimeManagementConfigOutput{
		UpdateRuntimeOn: new(rm.UpdateRuntimeOn), RuntimeVersionArn: opt(rm.RuntimeVersionARN),
		FunctionArn: new(qualifiedARN(t.name, t.qualifier, t.account, t.region)),
	}, nil
}
