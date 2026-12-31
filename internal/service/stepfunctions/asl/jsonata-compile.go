package asl

import (
	"slices"
	"strings"
	"time"

	"github.com/kylecannon/gostack/internal/jsonata"
)

// JSONata states. A string "{% ... %}" anywhere in a field that takes an
// expression is one. They are compiled with the definition and read $states
// and the workflow variables as bindings of the evaluation.

// The bounds of one expression.
const (
	// queryTimeout is how long an expression may run, the time AWS documents.
	queryTimeout = time.Second
	// queryMaxLength is the most items of an array, and characters of a
	// string, an expression may build.
	queryMaxLength = 1 << 20
)

// query is one compiled expression. It is never written once made, so
// executions share it.
type query struct {
	// text is the expression without its marks and the spaces around it, as
	// failures quote it, and field is where the state has it, "Output/a[0]".
	text  string
	field string
	// compiled is nil when text does not parse, and err is why: the state
	// that evaluates it fails, not the definition.
	compiled *jsonata.Expression
	err      error
	// names are the variables text may read, and states the members of
	// $states it may read.
	names  []string
	states statesMembers
}

// statesMembers is a set of the members of $states.
type statesMembers int

const (
	statesInput statesMembers = 1 << iota
	statesContext
	statesResult
	statesErrorOutput

	allStates = statesInput | statesContext | statesResult | statesErrorOutput
)

// statesNames are the members of $states by name, in the order the variable
// holds them.
var statesNames = []struct {
	name   string
	member statesMembers
}{
	{"input", statesInput}, {"context", statesContext}, {"result", statesResult}, {"errorOutput", statesErrorOutput},
}

// compileQuery compiles value, an expression with its marks, found at field.
func compileQuery(value, field string) *query {
	q := &query{text: strings.TrimSpace(value[len("{%") : len(value)-len("%}")]), field: field}

	compiled, err := jsonata.Compile(q.text, jsonata.Options{Timeout: queryTimeout, MaxLength: queryMaxLength})
	if err == nil {
		err = bindFunctions(compiled, q.text)
	}

	if err != nil {
		q.err = err

		return q
	}

	q.compiled = compiled
	q.findNames()

	return q
}

// findNames lists every $name in q's text, one inside a string or a comment
// too: a name too many costs a binding nothing reads.
func (q *query) findNames() {
	for rest := q.text; ; {
		_, after, ok := strings.Cut(rest, "$")
		if !ok {
			return
		}

		var name string

		name, rest = queryName(after)

		switch {
		case name == "states":
			q.states |= statesMemberOf(rest)
		case name != "" && !slices.Contains(q.names, name):
			q.names = append(q.names, name)
		default:
		}
	}
}

// queryName is the name text starts with, "" for none, and what follows it.
func queryName(text string) (name, rest string) {
	end := 0
	for end < len(text) && (isVariableByte(text[end]) || text[end] >= 0x80) {
		end++
	}

	return text[:end], text[end:]
}

// statesMemberOf is the member of $states that rest, the text after the
// variable, reads: all of them when it does not name one.
func statesMemberOf(rest string) statesMembers {
	const space = " \t\r\n"

	rest, dot := strings.CutPrefix(strings.TrimLeft(rest, space), ".")
	if !dot {
		return allStates
	}

	name, _ := queryName(strings.TrimLeft(rest, space))

	for _, s := range statesNames {
		if s.name == name {
			return s.member
		}
	}

	return allStates
}

// queryTemplate is the value of a field of a JSONata state: any JSON, in
// which every expression, at any depth, gives way to its result. A part that
// holds none is one literal.
type queryTemplate struct {
	query   *query
	literal any
	// keys and parts are the members of an object, and parts alone the items
	// of an array.
	keys   []string
	parts  []*queryTemplate
	object bool
}

// compileTemplate compiles v, found at field.
func compileTemplate(v any, field string) *queryTemplate {
	t := &queryTemplate{}

	switch x := v.(type) {
	case string:
		if isJSONataExpression(x) {
			t.query = compileQuery(x, field)

			return t
		}
	case []any:
		for i := range x {
			t.parts = append(t.parts, compileTemplate(x[i], field+"["+itoa(int64(i))+"]"))
		}
	case *Object:
		t.object, t.keys = true, x.Keys()
		for _, k := range t.keys {
			t.parts = append(t.parts, compileTemplate(x.Value(k), field+"/"+k))
		}
	default:
	}

	if !slices.ContainsFunc(t.parts, func(p *queryTemplate) bool { return !p.isLiteral() }) {
		return &queryTemplate{literal: v}
	}

	return t
}

// isLiteral reports whether t holds no expression.
func (t *queryTemplate) isLiteral() bool { return t.query == nil && t.parts == nil }

// The fields of a JSONata state, and of its catchers and choice rules, that
// take expressions.
const (
	fieldAssign           = "Assign"
	fieldOutput           = "Output"
	fieldArguments        = "Arguments"
	fieldCredentials      = "Credentials"
	fieldTimeoutSeconds   = "TimeoutSeconds"
	fieldHeartbeatSeconds = "HeartbeatSeconds"
	fieldCondition        = "Condition"
	fieldSeconds          = "Seconds"
	fieldTimestamp        = "Timestamp"
	fieldErrorName        = "Error"
	fieldCause            = "Cause"

	// Those of a Map state, its ReaderConfig and its ItemBatcher.
	fieldItems               = "Items"
	fieldItemSelector        = "ItemSelector"
	fieldMaxConcurrency      = "MaxConcurrency"
	fieldToleratedCount      = "ToleratedFailureCount"
	fieldToleratedPercentage = "ToleratedFailurePercentage"
	fieldMaxItems            = "MaxItems"
	fieldMaxItemsPerBatch    = "MaxItemsPerBatch"
	fieldMaxBytesPerBatch    = "MaxInputBytesPerBatch"
	fieldBatchInput          = "BatchInput"
)

var queryFieldNames = []string{
	fieldAssign, fieldOutput, fieldArguments, fieldCredentials, fieldTimeoutSeconds, fieldHeartbeatSeconds,
	fieldCondition, fieldSeconds, fieldTimestamp, fieldErrorName, fieldCause, fieldItems, fieldItemSelector,
	fieldMaxConcurrency, fieldToleratedCount, fieldToleratedPercentage, fieldMaxItems, fieldMaxItemsPerBatch,
	fieldMaxBytesPerBatch, fieldBatchInput,
}

// queryFields are those of the fields a state, or a part of one such as a
// catcher, a choice rule or an ItemReader, has, compiled, by name.
type queryFields map[string]*queryTemplate

// readQueries compiles the fields of o, found at the prefix at.
func readQueries(o *Object, at string) queryFields {
	q := queryFields{}

	for _, name := range queryFieldNames {
		if v, ok := o.Get(name); ok {
			q[name] = compileTemplate(v, at+name)
		}
	}

	return q
}
