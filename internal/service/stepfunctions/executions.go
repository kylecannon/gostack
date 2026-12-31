package stepfunctions

import (
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

// execution is one execution of a state machine, with the machine as it was
// when it started. The State's lock guards the map that holds it; the run
// guards itself.
type execution struct {
	arn  string
	name string
	// machineARN is the machine's ARN, the one a version was published from
	// for a run of a version; versionARN and aliasARN are "" when the run did
	// not go through one.
	machineARN string
	versionARN string
	aliasARN   string
	// instanceARN is the ARN of what ran: the version's for a version.
	instanceARN string
	machineName string
	// machine is the machine as the State held it, nil when there was none: what
	// tells it from one made later under the same ARN.
	machine *machine
	// mock is the SFN_MOCK_CONFIG test case the run uses, nil for none.
	mock        *asl.MockCase
	created     time.Time
	body        body
	input       any
	traceHeader *string
	start       time.Time
	// run is the run of the execution that goes on, or the last that did. It is
	// set, and replaced by a redrive, under the State's lock and read without:
	// whoever finds the execution in the State finds a run. One that is replaced
	// has ended.
	run atomic.Pointer[asl.Execution]
	// tokens are the client tokens that redrove the execution, nil before the
	// first, under the State's lock.
	tokens *redriveTokens
}

func (e *execution) express() bool { return e.body.Type == typeExpress }

// add stores e. An express execution is kept only while it runs, as nothing
// reads one back, so it never joins the order executions are listed in. The
// caller holds the lock.
func (s *State) add(e *execution) {
	s.executions[e.arn] = e

	if !e.express() {
		s.order = append(s.order, e)
	}
}

// drop forgets the express execution e once it has ended.
func (s *State) drop(e *execution) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.executions[e.arn] == e {
		delete(s.executions, e.arn)
	}

	s.forgetTokens(e.arn)
}

// executionARNPattern is LocalStack's _STATE_MACHINE_EXECUTION_ARN_REGEX.
var executionARNPattern = regexp.MustCompile(`^arn:` + partitions +
	`:states:[a-z0-9-]+:[0-9]{12}:(stateMachine|execution|express):[a-zA-Z0-9-_.]+(:\d+)?(:[a-zA-Z0-9-_.]+)*$`)

func checkExecutionARN(arn string) error {
	if !executionARNPattern.MatchString(arn) {
		return invalidARN(arn)
	}

	return nil
}

// errNotSupported is the error of an operation on a machine of the wrong type.
var errNotSupported = sfnapi.NewStateMachineTypeNotSupported(
	"This operation is not supported by this type of state machine")

// notInContext is the error of an operation on an execution of the wrong type.
func notInContext(kind string) error {
	return sfnapi.NewInvalidArn("Invalid Arn: 'Resource type not valid in this context: " + strings.ToLower(kind) + "'")
}

func executionMissing(arn string) error {
	return sfnapi.NewExecutionDoesNotExist("Execution Does Not Exist: '" + arn + "'")
}

// executionOf returns the execution arn names.
func (c call) executionOf(arn string) (*execution, error) {
	err := checkExecutionARN(arn)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()

	e := s.executions[arn]
	if e == nil {
		return nil, executionMissing(arn)
	}

	return e, nil
}

// standardOf returns the execution arn names, refused when it is an express
// one, whose history is not kept. An express ARN is refused before it is
// looked up, as an express execution is forgotten once it ends.
func (c call) standardOf(arn string) (*execution, error) {
	if parts := strings.Split(arn, ":"); len(parts) > arnResourceType && parts[arnResourceType] == "express" &&
		checkExecutionARN(arn) == nil {
		return nil, notInContext(typeExpress)
	}

	e, err := c.executionOf(arn)
	if err != nil {
		return nil, err
	}

	if e.express() {
		return nil, notInContext(e.body.Type)
	}

	return e, nil
}

// target is what a start runs: a machine or a version, and the alias that
// chose it.
type target struct {
	machineARN, versionARN, aliasARN, instanceARN, name string
	created                                             time.Time
	body                                                body
	machine                                             *machine
}

// targetOf looks up what arn runs. An alias picks one of its versions by
// weight. The caller holds the State's lock.
//
//nolint:revive // flag-parameter: whether the operation accepts an alias, which StartExecution alone does.
func (s *State) targetOf(arn string, aliases bool) (target, bool) {
	var t target

	if a := s.aliases[arn]; aliases && a != nil {
		t.aliasARN = a.ARN
		arn = pickRoute(a.Routing)
	}

	if m := s.machines[arn]; m != nil {
		t.machineARN, t.instanceARN, t.name, t.created, t.body = m.ARN, m.ARN, m.Name, m.Created, m.clone()
		t.machine = m

		return t, true
	}

	if v := s.versions[arn]; v != nil {
		t.machineARN, t.versionARN, t.instanceARN = v.MachineARN, v.ARN, v.ARN
		t.name, t.created, t.body = v.Name, v.Created, v.clone()
		t.machine = s.machines[v.MachineARN]

		return t, true
	}

	return target{}, false
}

// pickRoute picks a version of an alias's routing, each as often as its
// weight says.
func pickRoute(routes []route) string {
	if len(routes) == 0 {
		return ""
	}

	var total int32
	for _, r := range routes {
		total += r.Weight
	}

	if total <= 0 {
		return routes[0].VersionARN
	}

	n := rand.Int32N(total) //nolint:gosec // Routing weights need no secure randomness.
	for _, r := range routes {
		if n < r.Weight {
			return r.VersionARN
		}

		n -= r.Weight
	}

	return routes[len(routes)-1].VersionARN
}

// inputOf parses an execution's input: an empty object when there is none.
func inputOf(text *string) (any, error) {
	if text == nil {
		return asl.NewObject(), nil
	}

	v, err := asl.ParseJSON(*text)
	if err != nil {
		return nil, sfnapi.NewInvalidExecutionInput("Invalid State Machine Execution Input: '" + err.Error() + "'")
	}

	return v, nil
}

// executionARN is the ARN of the run name of the machine machineARN, of type
// typ.
func executionARN(machineARN, name, typ string) string {
	parts := strings.SplitN(machineARN, ":", arnFields)
	if len(parts) < arnFields {
		return machineARN + ":" + name
	}

	_, machineName, _ := strings.Cut(parts[5], ":")
	machineName = strings.ReplaceAll(machineName, ":", "")
	prefix := strings.Join(parts[:5], ":")

	if typ == typeExpress {
		return prefix + ":express:" + machineName + ":" + name + ":" + asl.NewUUID()
	}

	return prefix + ":execution:" + machineName + ":" + name
}

// StartExecution starts a run of a state machine, a version or an alias. A
// repeated request for a standard machine with the same name and input as a
// run still going answers with that run.
func (p *Provider) StartExecution(
	ctx context.Context, in *sfnapi.StartExecutionInput,
) (*sfnapi.StartExecutionOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.StateMachineArn)

	err = checkMachineARN(arn)
	if err != nil {
		return nil, err
	}

	base, _, _ := strings.Cut(arn, "#")

	s := c.state
	s.mu.Lock()
	t, ok := s.targetOf(base, true)
	s.mu.Unlock()

	if !ok {
		return nil, machineMissing(base)
	}

	//nolint:contextcheck // a function of an expression gets the context of its evaluation.
	e, prog, err := p.newExecution(t, arn, in.Name, in.Input, in.TraceHeader)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if old := s.executions[e.arn]; old != nil {
		if in.Name != nil && old.name == e.name && asl.Equal(old.input, e.input) && !old.express() &&
			old.run.Load().Result().Status == asl.StatusRunning {
			return &sfnapi.StartExecutionOutput{ExecutionArn: new(old.arn), StartDate: &protocol.Time{Time: old.start}}, nil
		}

		return nil, sfnapi.NewExecutionAlreadyExists("Execution Already Exists: '" + old.arn + "'")
	}

	// None starts once Shutdown was called. Close calls it before it takes the
	// lock of any State to stop the runs there are: a later one would run on.
	select {
	case <-p.stopping:
		return nil, errStopping
	default:
	}

	s.add(e)
	e.run.Store(asl.Start(p.config(s, e, prog)))

	return &sfnapi.StartExecutionOutput{ExecutionArn: new(e.arn), StartDate: &protocol.Time{Time: e.start}}, nil
}

// newExecution is a run of t, named name or a fresh UUID, with its input and
// program read, and the SFN_MOCK_CONFIG test case that arn, the machine ARN
// the call gave, names after a '#'.
func (p *Provider) newExecution(t target, arn string, name, input, traceHeader *string) (
	*execution, *asl.Program, error,
) {
	in, err := inputOf(input)
	if err != nil {
		return nil, nil, err
	}

	n := deref(name)
	if n == "" {
		n = asl.NewUUID()
	}

	e := &execution{
		arn: executionARN(t.machineARN, n, t.body.Type), name: n, machineARN: t.machineARN, versionARN: t.versionARN,
		aliasARN: t.aliasARN, instanceARN: t.instanceARN, machineName: t.name, created: t.created, body: t.body,
		machine: t.machine, input: in, traceHeader: traceHeader, start: p.now().UTC(),
	}

	if _, testCase, mocked := strings.Cut(arn, "#"); mocked {
		e.mock, err = p.mockCase(t.name, testCase)
		if err != nil {
			return nil, nil, err
		}
	}

	prog, err := e.body.program()
	if err != nil {
		return nil, nil, err
	}

	return e, prog, nil
}

// config is how the interpreter runs e, which s holds.
func (p *Provider) config(s *State, e *execution, prog *asl.Program) asl.Config {
	h := newHost(p, e.arn)
	h.kept = !e.express()

	cfg := asl.Config{
		Program: prog, Host: h, ARN: e.arn, Name: e.name, RoleARN: e.body.RoleARN,
		MachineARN: e.instanceARN, MachineName: e.machineName, Input: e.input, Start: e.start, Mock: e.mock,
		Redrivable: !e.express(),
	}

	if l, ok := p.executionLog(e); ok {
		cfg.OnEvents = l.publish
	}

	if e.express() {
		cfg.OnEnd = func() { s.drop(e) }
	}

	return cfg
}

// host is what the interpreter calls the provider for, on behalf of an
// execution in account and region.
type host struct {
	p               *Provider
	account, region string
	// execution is the execution's ARN, which its task tokens are kept by.
	execution string
	// kept is set for a STANDARD execution, which the State keeps with its task
	// tokens when it ends: SendTaskFailure takes the token of one that has ended,
	// as LocalStack does.
	kept bool
}

func newHost(p *Provider, executionARN string) host {
	account, region := accountRegion(executionARN)

	return host{p: p, account: account, region: region, execution: executionARN}
}

func (h host) Now() time.Time { return h.p.now().UTC() }

func (h host) After(d time.Duration, fn func()) func() { return h.p.timers.After(d, fn) }

// StartSyncExecution runs an express machine to its end and answers with its
// outcome.
func (p *Provider) StartSyncExecution(
	ctx context.Context, in *sfnapi.StartSyncExecutionInput,
) (*sfnapi.StartSyncExecutionOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.StateMachineArn)

	err = checkMachineARN(arn)
	if err != nil {
		return nil, err
	}

	base, _, _ := strings.Cut(arn, "#")

	s := c.state
	s.mu.Lock()
	t, ok := s.targetOf(base, false)
	s.mu.Unlock()

	switch {
	case !ok:
		return nil, machineMissing(base)
	case t.body.Type == typeStandard:
		return nil, errNotSupported
	}

	//nolint:contextcheck // a function of an expression gets the context of its evaluation.
	e, prog, err := p.newExecution(t, arn, in.Name, in.Input, in.TraceHeader)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if s.executions[e.arn] != nil {
		s.mu.Unlock()

		return nil, sfnapi.NewInvalidName("")
	}

	s.add(e)
	e.run.Store(asl.Start(p.config(s, e, prog)))
	s.mu.Unlock()

	run := e.run.Load()

	// A caller that gives up, or a gateway shutting down, stops the run: no
	// one could read an express run's outcome afterwards.
	select {
	case <-run.Done():
	case <-ctx.Done():
		run.Stop(nil, nil, p.now().UTC())

		return nil, fmt.Errorf("wait for the execution: %w", ctx.Err())
	case <-p.stopping:
		run.Stop(nil, nil, p.now().UTC())

		return nil, errStopping
	}

	return e.syncOutput(), nil
}

// The outcomes a synchronous run answers with.
const (
	syncSucceeded = "SUCCEEDED"
	syncFailed    = "FAILED"
	syncTimedOut  = "TIMED_OUT"
)

func (e *execution) syncOutput() *sfnapi.StartSyncExecutionOutput {
	r := e.run.Load().Result()
	out := &sfnapi.StartSyncExecutionOutput{
		ExecutionArn: new(e.arn), StateMachineArn: new(e.instanceARN), Name: new(e.name),
		StartDate: &protocol.Time{Time: e.start}, StopDate: &protocol.Time{Time: r.StopDate},
		Input: new(asl.Compact(e.input)), InputDetails: included(), OutputDetails: included(),
		TraceHeader: e.traceHeader,
	}

	switch r.Status {
	case asl.StatusSucceeded:
		out.Status = new(syncSucceeded)
		out.Output = new(asl.Compact(r.Output))
	case asl.StatusTimedOut:
		out.Status = new(syncTimedOut)
	default:
		out.Status = new(syncFailed)
	}

	if r.Status == asl.StatusFailed {
		out.Error, out.Cause = r.Error, r.Cause
	}

	return out
}

func included() *sfnapi.CloudWatchEventsExecutionDataDetails {
	return &sfnapi.CloudWatchEventsExecutionDataDetails{Included: new(true)}
}

// DescribeExecution answers with a standard execution.
func (p *Provider) DescribeExecution(
	ctx context.Context, in *sfnapi.DescribeExecutionInput,
) (*sfnapi.DescribeExecutionOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	e, err := c.standardOf(deref(in.ExecutionArn))
	if err != nil {
		return nil, err
	}

	// Before the lock: a run in the middle of a turn answers once it is through.
	r := e.run.Load().Result()

	c.state.mu.Lock()
	reason := c.state.notRedrivable(e, r, p.now().UTC())
	c.state.mu.Unlock()

	out := &sfnapi.DescribeExecutionOutput{
		ExecutionArn: new(e.arn), StateMachineArn: new(e.machineARN), Name: new(e.name), Status: new(r.Status),
		StartDate: &protocol.Time{Time: e.start}, Input: new(asl.Compact(e.input)), InputDetails: included(),
		TraceHeader: e.traceHeader, RedriveStatus: new(statusRedrivable),
		//nolint:gosec // G115: a history has room for fewer than 25,000 redrives.
		RedriveCount: new(int32(r.Redrives)),
	}

	if reason != "" {
		out.RedriveStatus, out.RedriveStatusReason = new(statusNotRedrivable), new(reason)
	}

	if r.Redrives > 0 {
		out.RedriveDate = &protocol.Time{Time: r.RedriveDate}
	}

	if r.Status != asl.StatusRunning {
		out.StopDate = &protocol.Time{Time: r.StopDate}
	}

	switch r.Status {
	case asl.StatusSucceeded:
		out.Output = new(asl.Compact(r.Output))
		out.OutputDetails = included()
	case asl.StatusFailed:
		out.Error, out.Cause = r.Error, r.Cause
	default:
	}

	if e.versionARN != "" {
		out.StateMachineVersionArn = new(e.versionARN)
	}

	if e.aliasARN != "" {
		out.StateMachineAliasArn = new(e.aliasARN)
	}

	return out, nil
}

// GetExecutionHistory answers with the events of a standard execution: every
// one that is left when the request names no page size, as LocalStack's callers
// expect, where AWS stops at 100, and a page at a time when it does.
func (p *Provider) GetExecutionHistory(
	ctx context.Context, in *sfnapi.GetExecutionHistoryInput,
) (*sfnapi.GetExecutionHistoryOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkPaging(in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}

	e, err := c.standardOf(deref(in.ExecutionArn))
	if err != nil {
		return nil, err
	}

	page := asl.HistoryPage{Reverse: in.ReverseOrder != nil && *in.ReverseOrder}
	if in.MaxResults != nil {
		page.Size = pageSize(in.MaxResults)
	}

	if in.NextToken != nil {
		page.From = historyStart(*in.NextToken, e.arn, page)
	}

	history, next, ok := e.run.Load().Events(page)
	if !ok {
		return nil, sfnapi.NewInvalidToken("Invalid Token: 'Invalid token'")
	}

	out := &sfnapi.GetExecutionHistoryOutput{Events: make([]sfnapi.HistoryEvent, len(history))}
	for i, ev := range history {
		out.Events[i] = *ev
	}

	if next != 0 {
		page.From = next
		out.NextToken = new(historyToken(e.arn, page))
	}

	return out, nil
}

// historyToken is the token of a page of arn's history: the event it starts at,
// and the order too, so that a walk cannot turn round.
func historyToken(arn string, page asl.HistoryPage) string {
	order := "forward:"
	if page.Reverse {
		order = "reverse:"
	}

	return tokenOf(order + strconv.FormatInt(page.From, 10) + ":" + arn)
}

// historyStart is the id of the event token starts page of arn's history at, or
// -1, which no event has, when historyToken did not make token for arn and the
// order of page.
func historyStart(token, arn string, page asl.HistoryPage) int64 {
	const none = -1

	text, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		return none
	}

	_, rest, _ := strings.Cut(string(text), ":")
	number, _, _ := strings.Cut(rest, ":")

	page.From, err = strconv.ParseInt(number, 10, 64)
	if err != nil || page.From <= 0 || token != historyToken(arn, page) {
		return none
	}

	return page.From
}

// StopExecution aborts a standard execution. One that has ended already is
// left as it is.
func (p *Provider) StopExecution(
	ctx context.Context, in *sfnapi.StopExecutionInput,
) (*sfnapi.StopExecutionOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	e, err := c.standardOf(deref(in.ExecutionArn))
	if err != nil {
		return nil, err
	}

	at := p.now().UTC()
	e.run.Load().Stop(in.Error, in.Cause, at)

	return &sfnapi.StopExecutionOutput{StopDate: &protocol.Time{Time: at}}, nil
}

// statusPendingRedrive is the status of a child execution that waits to be
// redriven, which only a map run's executions have.
const statusPendingRedrive = "PENDING_REDRIVE"

// executionStatuses are the statuses ListExecutions filters by, in the order
// its error lists them, and redriveFilters its other filter, in the order of
// the model.
var (
	executionStatuses = []string{
		asl.StatusSucceeded, asl.StatusTimedOut, statusPendingRedrive, asl.StatusAborted, asl.StatusFailed,
		asl.StatusRunning,
	}
	redriveFilters = []string{"REDRIVEN", "NOT_REDRIVEN"}
)

// maxExecutionTokenLength is the longest page token ListExecutions takes.
const maxExecutionTokenLength = 3096

// checkExecutionParent refuses a request that names neither a machine nor a map
// run, in LocalStack's words, and one that names both.
func checkExecutionParent(in *sfnapi.ListExecutionsInput) error {
	switch {
	case in.StateMachineArn == nil && in.MapRunArn == nil:
		return validationErrors([]string{"Must provide a StateMachine ARN or MapRun ARN"})
	case in.StateMachineArn != nil && in.MapRunArn != nil:
		return validationErrors([]string{"Must provide either a StateMachine ARN or a MapRun ARN, not both"})
	default:
		return nil
	}
}

// checkExecutionFilters refuses a filter that is not one of the model's, and
// those of redrives on the executions of a machine: AWS takes them with a map
// run alone.
func checkExecutionFilters(in *sfnapi.ListExecutionsInput) error {
	var problems []string

	oneOf := func(member, value string, values []string) string {
		return "Value '" + value + "' at '" + member + "' failed to satisfy constraint: " +
			"Member must satisfy enum value set: [" + strings.Join(values, ", ") + "]"
	}

	switch status := deref(in.StatusFilter); {
	case status == "":
	case !slices.Contains(executionStatuses, status):
		problems = append(problems, oneOf("statusFilter", status, executionStatuses))
	case status == statusPendingRedrive && in.MapRunArn == nil:
		problems = append(problems, "statusFilter "+statusPendingRedrive+" can be used only with a mapRunArn")
	default:
	}

	switch redrive := deref(in.RedriveFilter); {
	case redrive == "":
	case !slices.Contains(redriveFilters, redrive):
		problems = append(problems, oneOf("redriveFilter", redrive, redriveFilters))
	case in.MapRunArn == nil:
		problems = append(problems, "redriveFilter can be used only with a mapRunArn")
	default:
	}

	return validationErrors(problems)
}

// mapRunExecutions checks a ListExecutions of a map run and refuses it: the
// items of a distributed Map are counted and not kept as executions, and an
// empty list would say that the run started none.
func (s *State) mapRunExecutions(in *sfnapi.ListExecutionsInput) error {
	arn := deref(in.MapRunArn)

	err := checkMapRunARN(arn)
	if err != nil {
		return err
	}

	err = checkExecutionPaging(in.MaxResults, in.NextToken)
	if err != nil {
		return err
	}

	err = checkExecutionFilters(in)
	if err != nil {
		return err
	}

	_, _, ok := s.mapRunOf(arn)
	if !ok {
		return errResourceMissing
	}

	return awserr.NotImplemented("stepfunctions", "ListExecutions with a mapRunArn")
}

// ListExecutions answers with the executions of a standard machine or
// version, newest first, a page at a time. Those of a map run are not kept.
func (p *Provider) ListExecutions(
	ctx context.Context, in *sfnapi.ListExecutionsInput,
) (*sfnapi.ListExecutionsOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkExecutionParent(in)
	if err != nil {
		return nil, err
	}

	if in.MapRunArn != nil {
		return nil, c.state.mapRunExecutions(in)
	}

	arn := deref(in.StateMachineArn)

	err = checkMachineARN(arn)
	if err != nil {
		return nil, err
	}

	err = checkExecutionPaging(in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}

	t, ok, all := c.state.executionsOf(arn)

	switch {
	case !ok:
		return nil, machineMissing(arn)
	case t.body.Type != typeStandard:
		return nil, errNotSupported
	}

	err = checkExecutionFilters(in)
	if err != nil {
		return nil, err
	}

	filter := deref(in.StatusFilter)
	items := make([]sfnapi.ExecutionListItem, 0, len(all))

	for _, e := range all {
		item := e.listItem()
		if filter == "" || *item.Status == filter {
			items = append(items, item)
		}
	}

	slices.SortStableFunc(items, func(a, b sfnapi.ExecutionListItem) int {
		return cmp.Compare(b.StartDate.UnixNano(), a.StartDate.UnixNano())
	})

	pageItems, next := page(items, func(i sfnapi.ExecutionListItem) string { return *i.ExecutionArn }, in.NextToken,
		pageSize(in.MaxResults))

	return &sfnapi.ListExecutionsOutput{Executions: pageItems, NextToken: next}, nil
}

// executionsOf looks up the machine or version arn and the executions of it,
// oldest first.
func (s *State) executionsOf(arn string) (target, bool, []*execution) {
	s.mu.Lock()
	defer s.mu.Unlock()

	t, ok := s.targetOf(arn, false)

	var all []*execution

	for _, e := range s.order {
		if e.machineARN == arn || e.versionARN == arn {
			all = append(all, e)
		}
	}

	return t, ok, all
}

// listItem is e as ListExecutions lists it.
func (e *execution) listItem() sfnapi.ExecutionListItem {
	r := e.run.Load().Result()
	item := sfnapi.ExecutionListItem{
		ExecutionArn: new(e.arn), StateMachineArn: new(e.machineARN), Name: new(e.name), Status: new(r.Status),
		StartDate: &protocol.Time{Time: e.start},
	}

	if r.Status != asl.StatusRunning {
		item.StopDate = &protocol.Time{Time: r.StopDate}
	}

	// Only here: an execution that was never redriven has neither on AWS.
	if r.Redrives > 0 {
		//nolint:gosec // G115: a history has room for fewer than 25,000 redrives.
		item.RedriveCount = new(int32(r.Redrives))
		item.RedriveDate = &protocol.Time{Time: r.RedriveDate}
	}

	if e.versionARN != "" {
		item.StateMachineVersionArn = new(e.versionARN)
	}

	if e.aliasARN != "" {
		item.StateMachineAliasArn = new(e.aliasARN)
	}

	return item
}

// checkExecutionPaging is checkPaging with ListExecutions' longer token.
func checkExecutionPaging(maxResults *int32, nextToken *string) error {
	if nextToken != nil && len(*nextToken) > maxExecutionTokenLength {
		problem := "Value '" + *nextToken + "' at 'nextToken' failed to satisfy constraint: " +
			"Member must have length less than or equal to " + strconv.Itoa(maxExecutionTokenLength)
		if maxResults != nil && *maxResults > maxPageSize {
			return sfnapi.NewValidationException("2 validation errors detected: Value '" +
				strconv.Itoa(int(*maxResults)) + "' at 'maxResults' failed to satisfy constraint: " +
				"Member must have value less than or equal to " + strconv.Itoa(maxPageSize) + "; " + problem)
		}

		return sfnapi.NewValidationException("1 validation error detected: " + problem)
	}

	return checkPaging(maxResults, nil)
}

// DescribeStateMachineForExecution answers with the machine an execution ran,
// as it was when the execution started.
func (p *Provider) DescribeStateMachineForExecution(
	ctx context.Context, in *sfnapi.DescribeStateMachineForExecutionInput,
) (*sfnapi.DescribeStateMachineForExecutionOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	e, err := c.executionOf(deref(in.ExecutionArn))
	if err != nil {
		return nil, err
	}

	out := &sfnapi.DescribeStateMachineForExecutionOutput{
		StateMachineArn: new(e.machineARN), Name: new(e.machineName), Definition: new(e.body.Definition),
		RoleArn: new(e.body.RoleARN), UpdateDate: &protocol.Time{Time: e.created},
		LoggingConfiguration: e.body.Logging.output(),
		VariableReferences:   e.body.variableReferences(),
	}

	if e.body.RevisionID != "" {
		out.RevisionId = new(e.body.RevisionID)
	}

	return out, nil
}
