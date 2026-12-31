package stepfunctions

import (
	"context"
	"math"
	"strings"

	"github.com/kylecannon/gostack/internal/account"
	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

// TestState runs one state of a definition against an input and answers with
// its output, the state it hands over to and, at the inspection levels DEBUG
// and TRACE, what each stage of the state produced. Nothing is stored.

// Inspection levels.
const (
	inspectInfo  = "INFO"
	inspectDebug = "DEBUG"
	inspectTrace = "TRACE"
)

// unsupportedStates is LocalStack's message for a Map or Parallel state tested
// without a mock.
const unsupportedStates = "TestState API does not support Map or Parallel states. " +
	"Supported state types include: [Task, Wait, Pass, Succeed, Fail, Choice]"

// TestState implements the TestState operation.
func (p *Provider) TestState(ctx context.Context, in *sfnapi.TestStateInput) (*sfnapi.TestStateOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	cfg, err := p.testStateConfig(c, in) //nolint:contextcheck // a function gets the context of its evaluation.
	if err != nil {
		return nil, err
	}

	// A caller that gives up, or a gateway shutting down, ends the run.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		select {
		case <-p.stopping:
			cancel()
		case <-ctx.Done():
		}
	}()

	res := asl.RunTestState(ctx, cfg)

	// The run's execution ARN is its own, so the only tokens under it are the
	// activity tasks it handed out.
	c.state.forgetTokens(cfg.ARN)

	return testStateOutput(res, deref(in.InspectionLevel)), nil
}

// isBranching reports whether st is a Map or Parallel state, which TestState
// runs only mocked.
func isBranching(st *asl.State) bool {
	return st.IsType(asl.StateTypeMap) || st.IsType(asl.StateTypeParallel)
}

// testStateConfig checks the request and reads it into a run.
func (p *Provider) testStateConfig(c call, in *sfnapi.TestStateInput) (*asl.TestStateConfig, error) {
	definition := deref(in.Definition)
	single := in.StateName == nil

	prog, err := testStateProgram(definition, in.StateName)
	if err != nil {
		return nil, err
	}

	name := asl.StateName(in.StateName)

	st := prog.StateOf(name)
	if st == nil {
		return nil, sfnapi.NewValidationException("State not found in definition")
	}

	mock, err := checkTestMock(in, st)
	if err != nil {
		return nil, err
	}

	input, err := inputOf(in.Input)
	if err != nil {
		return nil, err
	}

	variables, tctx, err := testStateObjects(in, mock)
	if err != nil {
		return nil, err
	}

	machine := "TestState-" + strings.ReplaceAll(asl.NewUUID(), "-", "")[:8]
	machineARN := c.machineARN(machine)
	// The ARN has no part after the execution's name, unlike an EXPRESS one's.
	exec := asl.NewUUID()
	execARN := strings.Replace(machineARN, ":stateMachine:", ":express:", 1) + ":" + exec

	roleARN := deref(in.RoleArn)
	if in.RoleArn == nil {
		if st.IsType(asl.StateTypeTask) && in.Mock == nil {
			return nil, sfnapi.NewValidationException("RoleArn must be specified when testing a Task state")
		}

		roleARN = "arn:" + account.Partition(c.region) + ":iam::" + c.account + ":role/RoleFor-" + machine
	}

	cfg := &asl.TestStateConfig{
		Program: prog, State: name, Single: single, Host: newHost(p, execARN), Input: input,
		Variables: variables, Mock: mock, Context: tctx,
		ARN: execARN, Name: exec, RoleARN: roleARN, MachineARN: machineARN, MachineName: machine,
		Start: p.now().UTC(),
	}

	if sc := in.StateConfiguration; sc != nil {
		cfg.RetrierRetryCount = int64(count(sc.RetrierRetryCount))
		cfg.MapIterationFailureCount = int64(count(sc.MapIterationFailureCount))
	}

	return cfg, nil
}

// count is the value of an optional count, 0 for none.
func count(p *int32) int32 {
	if p == nil {
		return 0
	}

	return *p
}

// testStateObjects reads the variables and the context object of a request.
// A context object is read only with a mock, as LocalStack does.
func testStateObjects(in *sfnapi.TestStateInput, mock *asl.TestMock) (variables, tctx *asl.Object, err error) {
	if in.Variables != nil {
		v, perr := asl.ParseJSON(*in.Variables)
		if perr != nil {
			return nil, nil, sfnapi.NewValidationException("Invalid variables: '" + perr.Error() + "'")
		}

		variables, _ = v.(*asl.Object)
	}

	if in.Context != nil && mock != nil {
		tctx, err = parseTestContext(*in.Context)
	}

	return variables, tctx, err
}

// testStateProgram reads the definition of a request: a state machine when
// the request names a state of it, otherwise the one state.
func testStateProgram(definition string, stateName *string) (*asl.Program, error) {
	single := stateName == nil
	check := definition

	if single {
		check = asl.WrapState(definition)
	}

	diags := asl.Validate(check, asl.Options{})

	if single {
		// A state tested alone has no machine for its transitions to name.
		diags = slicesDeleteTransitions(diags)
	}

	if len(diags) > 0 {
		return nil, sfnapi.NewInvalidDefinition(asl.InvalidDefinitionMessage(diags))
	}

	var (
		prog *asl.Program
		err  error
	)

	if single {
		prog, err = asl.ParseState(definition)
	} else {
		prog, err = asl.ParseProgram(definition)
	}

	if err != nil {
		return nil, sfnapi.NewInvalidDefinition("Invalid State Machine Definition: '" + err.Error() + "'")
	}

	return prog, nil
}

func slicesDeleteTransitions(diags []asl.Diagnostic) []asl.Diagnostic {
	var out []asl.Diagnostic

	for _, d := range diags {
		if d.Code != asl.CodeTransition {
			out = append(out, d)
		}
	}

	return out
}

// checkTestMock checks the mock and the state configuration of the request
// against the state, and reads the mock.
func checkTestMock(in *sfnapi.TestStateInput, st *asl.State) (*asl.TestMock, error) {
	m := in.Mock

	if sc := in.StateConfiguration; sc != nil && sc.MapIterationFailureCount != nil {
		err := checkMapIterationFailureCount(m, *sc.MapIterationFailureCount)
		if err != nil {
			return nil, err
		}
	}

	if m == nil {
		if isBranching(st) {
			return nil, sfnapi.NewInvalidDefinition(unsupportedStates)
		}

		return nil, nil //nolint:nilnil // no mock is not an error
	}

	switch {
	case st.IsType(asl.StateTypePass) || st.IsType(asl.StateTypeFail) || st.IsType(asl.StateTypeSucceed):
		return nil, sfnapi.NewValidationException("State type '" + st.Type + "' is not supported when a mock is specified")
	case in.RevealSecrets != nil && *in.RevealSecrets:
		return nil, sfnapi.NewValidationException("TestState does not support RevealSecrets when a mock is specified.")
	case m.Result != nil && m.ErrorOutput != nil:
		return nil, sfnapi.NewValidationException(
			"A test mock should have only one of the following fields: [result, errorOutput].")
	}

	if m.ErrorOutput != nil {
		return &asl.TestMock{Throw: true, Error: deref(m.ErrorOutput.Error), Cause: deref(m.ErrorOutput.Cause)}, nil
	}

	if m.Result == nil {
		// A mock that says nothing is no mock. LocalStack then runs a Map's or
		// Parallel's branches for real, which TestState here does not, so it
		// refuses them as it refuses no mock at all.
		if isBranching(st) {
			return nil, sfnapi.NewInvalidDefinition(unsupportedStates)
		}

		return nil, nil //nolint:nilnil // no mock is not an error
	}

	v, err := asl.ParseJSON(*m.Result)
	if err != nil {
		return nil, sfnapi.NewValidationException("Mocked result must be valid JSON")
	}

	err = checkMockedResult(v, st)
	if err != nil {
		return nil, err
	}

	mode := asl.MockStrict
	if m.FieldValidationMode != nil {
		mode = *m.FieldValidationMode
	}

	if problem := st.MockResultProblem(v, mode); problem != "" {
		return nil, sfnapi.NewValidationException(problem)
	}

	return &asl.TestMock{Return: v}, nil
}

func checkMapIterationFailureCount(m *sfnapi.MockInput, count int32) error {
	if m == nil {
		return sfnapi.NewValidationException(
			"TestState does not support MapIterationFailureCount when a mock is not specified.")
	}

	if m.Result == nil || *m.Result == "" {
		return nil
	}

	v, err := asl.ParseJSON(*m.Result)
	if err != nil {
		return sfnapi.NewValidationException("Mocked result must be valid JSON")
	}

	if list, ok := v.([]any); ok && int(count) > len(list) {
		return sfnapi.NewValidationException(
			"Map iteration failure count must be less than or equal to the number of Map iterations")
	}

	return nil
}

// checkMockedResult checks that a mocked result has the shape the state's
// result has.
func checkMockedResult(v any, st *asl.State) error {
	_, isObject := v.(*asl.Object)
	list, isList := v.([]any)

	switch {
	case st.IsType(asl.StateTypeMap) && st.HasResultWriter() && !isObject:
		return sfnapi.NewValidationException("Mocked result must be a JSON object.")
	case st.IsType(asl.StateTypeMap) && !st.HasResultWriter() && !isList:
		return sfnapi.NewValidationException("Mocked result must be an array.")
	case st.IsType(asl.StateTypeParallel) && !isList:
		return sfnapi.NewValidationException("Mocked result must be an array.")
	case st.IsType(asl.StateTypeParallel) && len(list) != st.BranchCount():
		return sfnapi.NewValidationException(
			"Mocked result must contain the same number of items as number of Parallel branches.")
	}

	return nil
}

// contextTypes are the members of the context object a request may give, and
// the JSON type of each.
var contextTypes = map[string]map[string]string{
	"Execution":    {"Id": jsString, "Input": jsAny, jsName: jsString, "RoleArn": jsString, "StartTime": jsString},
	"State":        {"EnteredTime": jsString, jsName: jsString, "RetryCount": jsInteger},
	"StateMachine": {"Id": jsString, jsName: jsString},
	"Task":         {"Token": jsString},
}

const (
	jsName    = "Name"
	jsString  = "string"
	jsInteger = "integer"
	jsAny     = "any"
)

const contextInvalid = "Invalid Context object provided: "

// parseTestContext reads the context object of a request.
func parseTestContext(text string) (*asl.Object, error) {
	v, err := asl.ParseJSON(text)
	o, ok := v.(*asl.Object)

	if err != nil || !ok {
		return nil, sfnapi.NewValidationException(contextInvalid + text)
	}

	for _, k := range o.Keys() {
		if k == "Map" {
			return nil, sfnapi.NewValidationException(
				contextInvalid + "'Map' field is not supported when mocking a Context object")
		}

		members, known := contextTypes[k]
		if !known {
			return nil, sfnapi.NewValidationException(contextInvalid + "Field '" + k + "' is not allowed")
		}

		fields, _ := o.Get(k)

		err := checkContextMembers(k, members, fields)
		if err != nil {
			return nil, err
		}
	}

	return o, nil
}

// checkContextMembers checks the members of one part of a context object.
func checkContextMembers(part string, members map[string]string, v any) error {
	fields, ok := v.(*asl.Object)
	if !ok {
		return sfnapi.NewValidationException(contextInvalid + part + " must be a object")
	}

	for _, name := range fields.Keys() {
		want, known := members[name]
		if !known {
			return sfnapi.NewValidationException(contextInvalid + "Field '" + name + "' is not allowed")
		}

		got, _ := fields.Get(name)
		if !contextTypeIs(got, want) {
			return sfnapi.NewValidationException(contextInvalid + part + "." + name + " must be a " + want)
		}
	}

	return nil
}

func contextTypeIs(v any, typ string) bool {
	switch typ {
	case jsString:
		_, ok := v.(string)

		return ok
	case jsInteger:
		_, ok := v.(int64)

		return ok
	case jsAny:
		return true
	default:
		_, ok := v.(*asl.Object)

		return ok
	}
}

// testStateOutput is the answer of a run.
func testStateOutput(r *asl.TestStateResult, level string) *sfnapi.TestStateOutput {
	out := &sfnapi.TestStateOutput{Status: new(r.Status), Error: r.Error, Cause: r.Cause}

	if r.HasOutput {
		out.Output = new(asl.Spaced(r.Output))
	}

	if r.Next != "" {
		out.NextState = new(r.Next)
	}

	if level == inspectDebug || level == inspectTrace {
		out.InspectionData = inspectionData(r.Data)
	}

	return out
}

// inspectionData reads the recorded stages into the members of InspectionData.
func inspectionData(d *asl.Object) *sfnapi.InspectionData {
	text := func(k string) *string {
		v, ok := d.Get(k)
		if !ok {
			return nil
		}

		s, _ := v.(string)

		return &s
	}

	out := &sfnapi.InspectionData{
		Input: text("input"), AfterArguments: text("afterArguments"), AfterInputPath: text("afterInputPath"),
		AfterParameters: text("afterParameters"), Result: text("result"), AfterResultSelector: text("afterResultSelector"),
		AfterResultPath: text("afterResultPath"), Variables: text("variables"),
	}

	out.AfterItemsPath = text("afterItemsPath")

	num := func(k string) any {
		v, _ := d.Get(k)

		return v
	}

	if v, ok := num("maxConcurrency").(int64); ok {
		out.MaxConcurrency = new(int32(max(0, min(v, math.MaxInt32))))
	}

	if v, ok := num("toleratedFailureCount").(int64); ok {
		out.ToleratedFailureCount = new(int32(max(0, min(v, math.MaxInt32))))
	}

	if v, ok := num("toleratedFailurePercentage").(float64); ok {
		out.ToleratedFailurePercentage = new(v)
	}

	if v, ok := d.Get("errorDetails"); ok {
		if o, _ := v.(*asl.Object); o != nil {
			out.ErrorDetails = errorDetails(o)
		}
	}

	return out
}

func errorDetails(o *asl.Object) *sfnapi.InspectionErrorDetails {
	n := func(k string) *int32 {
		v, ok := o.Get(k)
		if !ok {
			return nil
		}

		i, _ := v.(int64)

		return new(int32(max(0, min(i, math.MaxInt32))))
	}

	return &sfnapi.InspectionErrorDetails{
		CatchIndex: n("catchIndex"), RetryIndex: n("retryIndex"),
		RetryBackoffIntervalSeconds: n("retryBackoffIntervalSeconds"),
	}
}
