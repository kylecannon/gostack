package asl

import (
	"errors"
	"strconv"
	"strings"
)

// Program is a state machine definition read for running: its states by name
// and the one it starts at. A Parallel branch and a Map's processor are
// Programs too.
type Program struct {
	StartAt string
	States  map[string]*State
	// Order is the names of States in the order the definition wrote them.
	Order []string
	// Timeout is TimeoutSeconds, 0 when the definition sets none.
	Timeout int64
	// UsesJSONata is set when a state of the program, or of one nested in it,
	// is written in JSONata.
	UsesJSONata bool
}

// State is one state of a Program.
type State struct {
	Name     string
	Type     string
	Language string
	Next     string

	// HasResult is whether a Pass state has a Result, Distributed whether a Map
	// state's processor is, and Express whether the child executions of that
	// are of type EXPRESS. They stand beside End for the State's size.
	End, HasResult, Distributed, Express bool

	InputPath  pathField
	OutputPath pathField
	ResultPath pathField

	Parameters     any
	ResultSelector any
	Result         any
	Assign         *Object

	// Choice.
	Choices []*choiceRule
	Default string

	// Wait.
	Seconds       *int64
	SecondsPath   string
	Timestamp     string
	TimestampPath string

	// Fail.
	Error, ErrorPath, Cause, CausePath *string

	// Parallel.
	Branches []*Program

	// Map.
	Processor          *Program
	ItemsPath          pathField
	ItemSelector       any
	MaxConcurrency     int64
	MaxConcurrencyPath string
	ItemReader         *itemReader
	ItemBatcher        *itemBatcher
	ResultWriter       *resourceCall
	Label              string
	tolerance          toleranceDecl

	// Task. TimeoutSeconds and HeartbeatSeconds are 0 when the state sets
	// none; the paths are "" then.
	Resource             string
	TimeoutSeconds       int64
	TimeoutSecondsPath   string
	HeartbeatSeconds     int64
	HeartbeatSecondsPath string
	Credentials          *Object
	task                 taskResource

	Retry []*retrier
	Catch []*catcher

	// queries are the fields of a JSONata state that take expressions, nil
	// for a JSONPath state. A JSONata state leaves these fields unset:
	// InputPath, OutputPath, ResultPath, Parameters, ResultSelector, Assign,
	// ItemsPath, ItemSelector, MaxConcurrency and MaxConcurrencyPath. Those of
	// a Wait and a Fail, a Task's timeouts, Credentials and tolerance hold
	// what the definition has; of them only whether Credentials and either
	// threshold are there is read.
	queries queryFields
}

// pathField is an InputPath, OutputPath, ResultPath or ItemsPath: unset, set
// to null, or set to an expression.
type pathField struct {
	set  bool
	null bool
	expr string
}

// expression is the path the field evaluates, $ when it is unset. ok is
// false when the field is null.
func (p pathField) expression() (string, bool) {
	switch {
	case !p.set:
		return "$", true
	case p.null:
		return "", false
	default:
		return p.expr, true
	}
}

type choiceRule struct {
	next     string
	op       string
	variable string
	value    any
	rules    []*choiceRule
	assign   *Object
	// queries are the fields of a JSONata state's rule.
	queries queryFields
}

type retrier struct {
	errors      []string
	interval    int64
	maxAttempts int64
	backoff     float64
	maxDelay    int64
	jitter      bool
}

type catcher struct {
	errors     []string
	next       string
	resultPath pathField
	assign     *Object
	// queries are the fields of a JSONata state's catcher.
	queries queryFields
}

// errDefinition is a definition that cannot run.
var errDefinition = errors.New("the definition cannot be read")

// ParseProgram reads a definition, which Validate has accepted, into a
// Program.
func ParseProgram(definition string) (*Program, error) {
	v, err := ParseJSON(definition)
	if err != nil {
		return nil, err
	}

	o, ok := v.(*Object)
	if !ok {
		return nil, errDefinition
	}

	return readProgram(o, languageOf(o, JSONPath))
}

// languageOf is the QueryLanguage o names, or orElse when it names none.
func languageOf(o *Object, orElse string) string {
	if l, ok := str(o, "QueryLanguage"); ok {
		return l
	}

	return orElse
}

// readProgram reads a state machine body whose states default to the query
// language top, that of the whole machine: a Parallel or Map state that names
// one of its own does not pass it on.
func readProgram(o *Object, top string) (*Program, error) {
	p := &Program{States: map[string]*State{}}
	p.StartAt, _ = str(o, "StartAt")
	p.Timeout, _ = integer(o, "TimeoutSeconds")

	statesValue, _ := o.Get("States")

	states, ok := statesValue.(*Object)
	if !ok {
		return nil, errDefinition
	}

	for _, name := range states.Keys() {
		so, ok := states.Value(name).(*Object)
		if !ok {
			return nil, errDefinition
		}

		st, err := readState(name, so, top)
		if err != nil {
			return nil, err
		}

		p.States[name] = st
		p.Order = append(p.Order, name)

		if st.Language == JSONata {
			p.UsesJSONata = true
		}

		for _, b := range st.Branches {
			p.UsesJSONata = p.UsesJSONata || b.UsesJSONata
		}

		if st.Processor != nil {
			p.UsesJSONata = p.UsesJSONata || st.Processor.UsesJSONata
		}
	}

	if p.States[p.StartAt] == nil {
		return nil, errDefinition
	}

	return p, nil
}

func str(o *Object, name string) (string, bool) {
	v, _ := o.Get(name)
	s, ok := v.(string)

	return s, ok
}

func strPtr(o *Object, name string) *string {
	if s, ok := str(o, name); ok {
		return &s
	}

	return nil
}

func integer(o *Object, name string) (int64, bool) {
	v, ok := o.Get(name)
	if !ok {
		return 0, false
	}

	switch t := v.(type) {
	case int64:
		return t, true
	case float64:
		return int64(t), true
	}

	return 0, false
}

func path(o *Object, name string) pathField {
	v, ok := o.Get(name)
	if !ok {
		return pathField{}
	}

	if v == nil {
		return pathField{set: true, null: true}
	}

	s, _ := v.(string)

	return pathField{set: true, expr: s}
}

// State types.
const (
	typePass     = "Pass"
	typeTask     = "Task"
	typeChoice   = "Choice"
	typeWait     = "Wait"
	typeSucceed  = "Succeed"
	typeFail     = "Fail"
	typeParallel = "Parallel"
	typeMap      = "Map"
)

// The fields of a Map state that hold its processor: ItemProcessor, or the
// older Iterator.
const (
	fieldItemProcessor = "ItemProcessor"
	fieldIterator      = "Iterator"
	fieldBranches      = "Branches"
)

// readPaths reads the fields every JSONPath state may have.
func (st *State) readPaths(o *Object) {
	st.InputPath = path(o, "InputPath")
	st.OutputPath = path(o, "OutputPath")
	st.ResultPath = path(o, "ResultPath")
	st.Parameters, _ = o.Get("Parameters")
	st.ResultSelector, _ = o.Get("ResultSelector")

	if a, ok := o.Get("Assign"); ok {
		st.Assign, _ = a.(*Object)
	}
}

// readState reads the state o called name of a machine whose query language
// is top.
func readState(name string, o *Object, top string) (*State, error) {
	st := &State{Name: name, Language: languageOf(o, top)}
	st.Type, _ = str(o, "Type")
	st.Next, _ = str(o, "Next")
	end, _ := o.Get("End")
	st.End, _ = end.(bool)
	st.Result, st.HasResult = o.Get("Result")

	if st.Language == JSONata {
		st.queries = readQueries(o, "")
	} else {
		st.readPaths(o)
	}

	var err error

	switch st.Type {
	case typeChoice:
		err = st.readChoice(o)
	case typeWait:
		st.readWait(o)
	case typeFail:
		st.Error, st.ErrorPath = strPtr(o, "Error"), strPtr(o, "ErrorPath")
		st.Cause, st.CausePath = strPtr(o, "Cause"), strPtr(o, "CausePath")
	case typeParallel:
		err = st.readParallel(o, top)
	case typeMap:
		err = st.readMap(o, top)
	case typeTask:
		st.readTask(o)
	default:
	}

	if err != nil {
		return nil, err
	}

	st.Retry = readList(o, "Retry", readRetrier)
	st.Catch = readList(o, "Catch", st.readCatcher)

	return st, nil
}

// readList reads each object of the list o's field name holds with read,
// which gets its place too.
func readList[T any](o *Object, name string, read func(i int, o *Object) T) []T {
	v, _ := o.Get(name)
	list, _ := v.([]any)

	var out []T

	for i, x := range list {
		if xo, ok := x.(*Object); ok {
			out = append(out, read(i, xo))
		}
	}

	return out
}

func (st *State) readTask(o *Object) {
	st.Resource, _ = str(o, "Resource")
	st.task = parseResource(st.Resource)
	st.TimeoutSeconds, _ = integer(o, "TimeoutSeconds")
	st.TimeoutSecondsPath, _ = str(o, "TimeoutSecondsPath")
	st.HeartbeatSeconds, _ = integer(o, "HeartbeatSeconds")
	st.HeartbeatSecondsPath, _ = str(o, "HeartbeatSecondsPath")

	if c, ok := o.Get("Credentials"); ok {
		st.Credentials, _ = c.(*Object)
	}
}

func (st *State) readWait(o *Object) {
	if n, ok := integer(o, "Seconds"); ok {
		st.Seconds = &n
	}

	st.SecondsPath, _ = str(o, "SecondsPath")
	st.Timestamp, _ = str(o, "Timestamp")
	st.TimestampPath, _ = str(o, "TimestampPath")
}

func (st *State) readChoice(o *Object) error {
	st.Default, _ = str(o, "Default")

	choices, _ := o.Get("Choices")
	list, _ := choices.([]any)

	for i, c := range list {
		co, ok := c.(*Object)
		if !ok {
			return errDefinition
		}

		rule := readRule(co)
		if st.queries != nil {
			rule.queries = readQueries(co, "Choices["+strconv.Itoa(i)+"]/")
		}

		st.Choices = append(st.Choices, rule)
	}

	return nil
}

func (st *State) readParallel(o *Object, top string) error {
	branches, _ := o.Get("Branches")
	list, _ := branches.([]any)

	for _, b := range list {
		bo, ok := b.(*Object)
		if !ok {
			return errDefinition
		}

		prog, err := readProgram(bo, top)
		if err != nil {
			return err
		}

		st.Branches = append(st.Branches, prog)
	}

	return nil
}

func (st *State) readMap(o *Object, top string) error {
	processor, ok := o.Get(fieldItemProcessor)
	if !ok {
		processor, _ = o.Get(fieldIterator)
	}

	po, ok := processor.(*Object)
	if !ok {
		return errDefinition
	}

	prog, err := readProgram(po, top)
	if err != nil {
		return err
	}

	st.Processor = prog

	cfg, _ := po.Get("ProcessorConfig")
	if co, ok := cfg.(*Object); ok {
		mode, _ := str(co, "Mode")
		typ, _ := str(co, "ExecutionType")
		st.Distributed, st.Express = mode == "DISTRIBUTED", typ == "EXPRESS"
	}

	st.Label, _ = str(o, "Label")
	st.tolerance = readTolerance(o)

	if st.queries == nil {
		st.ItemsPath = path(o, "ItemsPath")
		st.ItemSelector, _ = o.Get(fieldItemSelector)
		st.MaxConcurrency, _ = integer(o, fieldMaxConcurrency)
		st.MaxConcurrencyPath, _ = str(o, "MaxConcurrencyPath")
	}

	st.readDataset(o)

	return nil
}

// readDataset reads the fields that say where the items of a distributed Map
// come from, how they are grouped and where their results go.
func (st *State) readDataset(o *Object) {
	const reader, writer, batcher = "ItemReader", "ResultWriter", "ItemBatcher"

	if r, ok := o.Get(reader); ok {
		ro, _ := r.(*Object)
		st.ItemReader = st.readItemReader(ro, reader)
	}

	if w, ok := o.Get(writer); ok {
		wo, _ := w.(*Object)
		st.ResultWriter = st.readResourceCall(wo, writer)
	}

	if b, ok := o.Get(batcher); ok {
		bo, _ := b.(*Object)
		st.ItemBatcher = st.readItemBatcher(bo, batcher)
	}
}

func errorNames(o *Object) []string {
	v, _ := o.Get("ErrorEquals")
	list, _ := v.([]any)
	names := make([]string, 0, len(list))

	for _, x := range list {
		if s, ok := x.(string); ok {
			names = append(names, s)
		}
	}

	return names
}

// A retrier's defaults, as the ASL specification gives them.
const (
	defaultInterval    = 1
	defaultMaxAttempts = 3
	defaultBackoff     = 2.0
)

func readRetrier(_ int, o *Object) *retrier {
	r := &retrier{
		errors: errorNames(o), interval: defaultInterval, maxAttempts: defaultMaxAttempts, backoff: defaultBackoff,
		maxDelay: maxDelaySeconds,
	}

	if n, ok := integer(o, "IntervalSeconds"); ok {
		r.interval = n
	}

	if n, ok := integer(o, "MaxAttempts"); ok {
		r.maxAttempts = n
	}

	if v, ok := o.Get("BackoffRate"); ok {
		if f, ok := toFloat(v); ok {
			r.backoff = f
		}
	}

	if n, ok := integer(o, "MaxDelaySeconds"); ok {
		r.maxDelay = n
	}

	jitter, _ := str(o, "JitterStrategy")
	r.jitter = jitter == "FULL"

	return r
}

// maxDelaySeconds is MaxDelaySeconds when a retrier sets none.
const maxDelaySeconds = 31622401

// readCatcher reads the catcher o, the one at i of st's Catch.
func (st *State) readCatcher(i int, o *Object) *catcher {
	c := &catcher{errors: errorNames(o)}
	c.next, _ = str(o, "Next")

	if st.queries != nil {
		c.queries = readQueries(o, "Catch["+strconv.Itoa(i)+"]/")

		return c
	}

	c.resultPath = path(o, "ResultPath")

	if a, ok := o.Get("Assign"); ok {
		c.assign, _ = a.(*Object)
	}

	return c
}

// choiceOperators are the comparison operators of a choice rule: every
// comparison with its *Path form, and the operators that take no path.
var choiceOperators = func() map[string]bool {
	ops := map[string]bool{}

	for _, base := range []string{
		opBooleanEquals, "NumericEquals", "NumericGreaterThan", "NumericGreaterThanEquals", "NumericLessThan",
		"NumericLessThanEquals", "StringEquals", "StringGreaterThan", "StringGreaterThanEquals", "StringLessThan",
		"StringLessThanEquals", "TimestampEquals", "TimestampGreaterThan", "TimestampGreaterThanEquals",
		"TimestampLessThan", "TimestampLessThanEquals",
	} {
		ops[base] = true
		ops[base+"Path"] = true
	}

	for _, op := range []string{
		"StringMatches", "IsNull", "IsBoolean", "IsNumeric", "IsString", opIsPresent, "IsTimestamp",
	} {
		ops[op] = true
	}

	return ops
}()

func readRule(o *Object) *choiceRule {
	r := &choiceRule{}
	r.next, _ = str(o, "Next")
	r.variable, _ = str(o, "Variable")

	if a, ok := o.Get("Assign"); ok {
		r.assign, _ = a.(*Object)
	}

	for _, k := range o.Keys() {
		switch {
		case k == "And" || k == "Or":
			r.op = k

			list, _ := o.Value(k).([]any)
			for _, x := range list {
				if xo, ok := x.(*Object); ok {
					r.rules = append(r.rules, readRule(xo))
				}
			}
		case k == "Not":
			r.op = k

			if xo, ok := o.Value(k).(*Object); ok {
				r.rules = []*choiceRule{readRule(xo)}
			}
		case choiceOperators[k]:
			r.op = k
			r.value = o.Value(k)
		case strings.HasPrefix(k, "Condition"):
			r.op = k
		default:
		}
	}

	return r
}
