package stepfunctions

import (
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

// Machine types.
const (
	typeStandard = "STANDARD"
	typeExpress  = "EXPRESS"
)

// logOff is the logging level a machine has when the request names none.
const logOff = "OFF"

// logging is a machine's logging configuration as the request gave it, with
// the level and includeExecutionData defaulted.
type logging struct {
	Level                string `json:"level"`
	IncludeExecutionData bool   `json:"includeExecutionData"`
	// Destinations are the log group ARNs of the destinations, "" for one that
	// names none. It is nil when the request had no destinations and empty
	// when it had an empty list, which DescribeStateMachine shows as given.
	Destinations []string `json:"destinations,omitzero"`
}

// equal reports whether l and o are the same configuration, as CreateStateMachine
// compares them for idempotency.
func (l *logging) equal(o *logging) bool {
	return l.Level == o.Level && l.IncludeExecutionData == o.IncludeExecutionData &&
		(l.Destinations == nil) == (o.Destinations == nil) && slices.Equal(l.Destinations, o.Destinations)
}

// encryption is a machine's encryption configuration as the request gave it.
type encryption struct {
	Type        string  `json:"type"`
	KMSKeyID    *string `json:"kmsKeyId,omitzero"`
	ReusePeriod *int32  `json:"reusePeriod,omitzero"`
}

// tag is one tag of a machine. A machine's tags keep the order they were
// first set in.
type tag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// body is what a machine and each of its versions hold: the definition and
// how it runs.
type body struct {
	Definition string      `json:"definition"`
	RoleARN    string      `json:"roleArn"`
	Type       string      `json:"type"`
	Logging    logging     `json:"logging"`
	Tracing    *bool       `json:"tracing,omitzero"`
	Encryption *encryption `json:"encryption,omitzero"`
	// RevisionID is "" until UpdateStateMachine first changes the machine.
	RevisionID string `json:"revisionId,omitzero"`
	// refs holds what is read from Definition once, on the first describe or
	// start, so neither a create nor a restore parses the definition for it. A
	// copy of the body shares it with the definition it belongs to;
	// withDefinition and buildState give a body a new one.
	refs *references
}

// references is what is read from one definition once: asl.VariableReferences,
// and the program, when it has JSONata states. Compiling their expressions
// costs the most of a start; a program without any is read at each start.
type references struct {
	once    sync.Once
	refs    map[string][]string
	program atomic.Pointer[asl.Program]
}

// program is b's definition ready to run. Safe for concurrent use: a program
// is never written once read, so executions share it.
func (b *body) program() (*asl.Program, error) {
	if b.refs != nil {
		if p := b.refs.program.Load(); p != nil {
			return p, nil
		}
	}

	p, err := asl.ParseProgram(b.Definition)
	if err != nil {
		return nil, awserr.Internal("parse the definition: " + err.Error())
	}

	if b.refs != nil && p.UsesJSONata {
		b.refs.program.Store(p)
	}

	return p, nil
}

// withDefinition sets b's definition, with references not read yet.
func (b *body) withDefinition(definition string) {
	b.Definition = definition
	b.refs = new(references)
}

// variableReferences is asl.VariableReferences of b's definition, read on the
// first call. Safe for concurrent use: the result is never written once read.
func (b *body) variableReferences() map[string][]string {
	if b.refs == nil {
		return asl.VariableReferences(b.Definition)
	}

	b.refs.once.Do(func() { b.refs.refs = asl.VariableReferences(b.Definition) })

	return b.refs.refs
}

// machine is a state machine: its current revision, the versions published from
// it and its tags.
type machine struct {
	body

	Name    string    `json:"name"`
	ARN     string    `json:"arn"`
	Created time.Time `json:"created"`
	Tags    []tag     `json:"tags,omitzero"`
	// LastVersion is the number of the latest version published, 0 before
	// any. Numbers are never reused, even after a version is deleted.
	LastVersion int `json:"lastVersion,omitzero"`
	// Published maps a revision id to the ARN of the version published from
	// it.
	Published map[string]string `json:"published,omitzero"`
}

// setTag sets one tag, in place when the key is already set.
func (m *machine) setTag(key, value string) {
	for i := range m.Tags {
		if m.Tags[i].Key == key {
			m.Tags[i].Value = value

			return
		}
	}

	m.Tags = append(m.Tags, tag{Key: key, Value: value})
}

// version is a published version of a machine: the revision it was published
// from, frozen.
type version struct {
	body

	Number      int       `json:"number"`
	ARN         string    `json:"arn"`
	MachineARN  string    `json:"machineArn"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitzero"`
	Created     time.Time `json:"created"`
}

// route is one entry of an alias's routing configuration.
type route struct {
	VersionARN string `json:"versionArn"`
	Weight     int32  `json:"weight"`
}

// alias is a name that routes executions to one or two versions of a machine.
type alias struct {
	Name        string    `json:"name"`
	ARN         string    `json:"arn"`
	MachineARN  string    `json:"machineArn"`
	Description string    `json:"description,omitzero"`
	Routing     []route   `json:"routing"`
	Created     time.Time `json:"created"`
	Updated     time.Time `json:"updated"`
}

// State is the state machines of one account and region with their versions
// and aliases, each by ARN. Its lock guards all three maps and everything in
// them: a machine, version or alias is never read or written without it. A
// definition is checked and a log group looked up with no lock held, so an
// operation that does either looks its machine up again after.
type State struct {
	mu       sync.Mutex
	machines map[string]*machine
	versions map[string]*version
	aliases  map[string]*alias
	// executions are the runs started here by ARN, and order holds them in
	// the order they started. Neither is persisted: a run does not outlive
	// the process.
	executions map[string]*execution
	order      []*execution

	// taskMu guards the task tokens and the activities. An execution takes
	// it under its own lock, so nothing holding it calls into an execution.
	taskMu sync.Mutex
	// tokens are the task tokens of the executions here, and execTokens those of
	// each execution that is dropped when it ends, by its ARN, for forgetTokens.
	tokens     map[string]*asl.Callback
	execTokens map[string][]string
	// activities are the activities by ARN, and activityOrder their ARNs in
	// the order they were created.
	activities    map[string]*activity
	activityOrder []string
}

func newState(string, string) *State {
	s := &State{}
	s.clear()

	return s
}

// clear empties the maps. The caller holds the lock or owns the State alone.
func (s *State) clear() {
	s.machines = map[string]*machine{}
	s.versions = map[string]*version{}
	s.aliases = map[string]*alias{}
	s.executions = map[string]*execution{}
	s.order = nil

	s.taskMu.Lock()
	// A poller waiting on an activity that goes finds it gone.
	for _, a := range s.activities {
		a.signal()
	}

	s.tokens = map[string]*asl.Callback{}
	s.execTokens = map[string][]string{}
	s.activities = map[string]*activity{}
	s.activityOrder = nil
	s.taskMu.Unlock()
}

// reset empties the State in place.
func (s *State) reset() {
	s.mu.Lock()
	runs := slices.Collect(maps.Values(s.executions))
	s.clear()
	s.mu.Unlock()

	// A run still going stops here rather than running on unreachable. No
	// redrive replaces it from here on: none finds its execution.
	for _, e := range runs {
		e.run.Load().Stop(nil, nil, time.Now())
	}
}

// newUUID is a random version 4 UUID, the form of a revision id.
func newUUID() string { return asl.NewUUID() }
