package asl

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Diagnostic codes, as ValidateStateMachineDefinition reports them and as
// CreateStateMachine's InvalidDefinition message starts.
const (
	CodeSchema      = "SCHEMA_VALIDATION_FAILED"
	CodeTransition  = "MISSING_TRANSITION_TARGET"
	CodeInvalidJSON = "INVALID_JSON_DESCRIPTION"
)

// Query languages a definition or a state names in QueryLanguage.
const (
	JSONPath = "JSONPath"
	JSONata  = "JSONata"
)

// Diagnostic is one thing wrong with a definition.
type Diagnostic struct {
	Code    string
	Message string
	// Location is the JSON pointer of the field at fault, such as
	// "/States/Wait/Timestamp", or "" when the definition is not an object.
	Location string
	// whole marks a Message that is the InvalidDefinition message itself,
	// quoted by nothing.
	whole bool
}

// String is the diagnostic as InvalidDefinition's message quotes it: the code,
// the message and, when there is one, " at " and the location.
func (d Diagnostic) String() string {
	if d.whole {
		return d.Message
	}

	text := d.Code + ": " + d.Message
	// A definition that is not JSON is located inside its message already.
	if d.Location != "" && d.Code != CodeInvalidJSON {
		text += " at " + d.Location
	}

	return text
}

// InvalidDefinitionMessage is the message of the InvalidDefinition error for
// diags, which must not be empty. One diagnostic is quoted alone; several are
// each quoted and joined, as AWS lists them.
func InvalidDefinitionMessage(diags []Diagnostic) string {
	if len(diags) == 1 && diags[0].whole {
		return diags[0].Message
	}

	if len(diags) == 1 {
		return "Invalid State Machine Definition: '" + diags[0].String() + "'"
	}

	parts := make([]string, len(diags))
	for i := range diags {
		parts[i] = "'" + diags[i].String() + "'"
	}

	return "Invalid State Machine Definition: '" + strings.Join(parts, ", ") + "'"
}

// Options are the facts about the machine a definition is checked for.
type Options struct {
	// Express is set for an EXPRESS state machine, which may not wait for a
	// task token, run a .sync integration or call an activity.
	Express bool
}

// Validate checks definition and returns what is wrong with it, nil when
// nothing is.
func Validate(definition string, opts Options) []Diagnostic {
	if strings.TrimSpace(definition) == "" {
		return []Diagnostic{{Code: CodeSchema, Message: "Definition must be a valid JSON object"}}
	}

	var root any

	err := json.Unmarshal([]byte(definition), &root)
	if err != nil {
		return []Diagnostic{invalidJSON(definition, err)}
	}

	obj, ok := root.(map[string]any)
	if !ok {
		return []Diagnostic{{Code: CodeSchema, Message: "Definition must be a valid JSON object"}}
	}

	v := &validator{opts: opts}

	language := JSONPath
	if ql, set := obj["QueryLanguage"]; set {
		switch ql {
		case JSONPath, JSONata:
			language, _ = ql.(string)
		default:
			v.add(CodeSchema, "The value for the field 'QueryLanguage' must be one of [JSONPath, JSONata]", "/QueryLanguage")
		}
	}

	v.top = language
	v.machine(obj, "", language)

	if v.diags == nil && v.fault != "" && v.parseFault {
		return []Diagnostic{{Code: CodeSchema, Message: parserErrorMessage(v.fault, definition), whole: true}}
	}

	if v.diags == nil && v.fault != "" {
		return []Diagnostic{{Code: CodeSchema, Message: valueErrorMessage(v.fault, definition), whole: true}}
	}

	return v.diags
}

// maxQuotedSource is how much of a definition that is not JSON its diagnostic
// quotes, as Jackson's error location does.
const maxQuotedSource = 500

// invalidJSON is the diagnostic for a definition that is not JSON, in the form
// of AWS's Java parser (Jackson): a word where a value belongs is an
// unrecognized token, located at the line and column just after it. Any other
// fault gets Go's complaint, located where Go's parser stopped.
func invalidJSON(definition string, err error) Diagnostic {
	offset := 0
	if syntax, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
		offset = min(int(syntax.ByteOffset), len(definition))
	}

	message := describeJSONError(err)

	// Go stops inside a bad word ("nope" fails at 'p'); Jackson reports the
	// whole word.
	start := offset
	for start > 0 && isWordByte(definition[start-1]) {
		start--
	}

	end := offset
	for end < len(definition) && isWordByte(definition[end]) {
		end++
	}

	if end > start {
		message = "Unrecognized token '" + definition[start:end] +
			"': was expecting (JSON String, Number, Array, Object or token 'null', 'true' or 'false')"
		offset = end
	}

	line, column := 1, 1
	for _, r := range definition[:offset] {
		if r == '\n' {
			line++
			column = 1
		} else {
			column++
		}
	}

	source := definition + "\""
	if len(definition) > maxQuotedSource {
		source = definition[:maxQuotedSource] + "\"[truncated " + strconv.Itoa(len(definition)-maxQuotedSource) + " chars]"
	}

	location := fmt.Sprintf("[Source: (String)\"%s; line: %d, column: %d]", source, line, column)

	return Diagnostic{Code: CodeInvalidJSON, Message: message + "\n at " + location, Location: location}
}

// isWordByte reports whether c may be part of a bare word, as Java's
// isJavaIdentifierPart allows for ASCII.
func isWordByte(c byte) bool {
	return isLetter(c) || c == '_' || c == '$'
}

// describeJSONError is the parser's complaint without Go's prefix.
func describeJSONError(err error) string {
	var syntax *jsontext.SyntacticError
	if errors.As(err, &syntax) && syntax.Err != nil {
		return syntax.Err.Error()
	}

	return err.Error()
}

// validator gathers diagnostics over one definition.
type validator struct {
	opts  Options
	top   string
	diags []Diagnostic
	// fault is the first ValueError argument building the definition raises
	// in LocalStack, reported only when no diagnostic is.
	fault string
	// parseFault marks a fault that LocalStack's parser raises, before it
	// builds anything, rather than a ValueError.
	parseFault bool
}

func (v *validator) add(code, message, location string) {
	v.diags = append(v.diags, Diagnostic{Code: code, Message: message, Location: location})
}

// required reports the fields of names that obj lacks, in the order given, as
// one diagnostic at location. It returns whether all were present.
func (v *validator) required(obj map[string]any, location string, names ...string) bool {
	var lacking []string

	for _, name := range names {
		if _, ok := obj[name]; !ok {
			lacking = append(lacking, name)
		}
	}

	if len(lacking) == 0 {
		return true
	}

	v.add(CodeSchema, "These fields are required: ["+strings.Join(lacking, ", ")+"]", locationOr(location))

	return false
}

// locationOr is location, or "/" for the definition's root.
func locationOr(location string) string {
	if location == "" {
		return "/"
	}

	return location
}

// machine checks a state machine body: the definition itself, a Parallel
// branch or a Map's processor, at location. language is the query language
// its states default to.
func (v *validator) machine(obj map[string]any, location, language string) {
	if !v.required(obj, location, "States", "StartAt") {
		return
	}

	states, ok := obj["States"].(map[string]any)
	if !ok {
		v.add(CodeSchema, "The value for the field 'States' must be an object", location+"/States")

		return
	}

	startAt, ok := obj["StartAt"].(string)
	if !ok {
		v.add(CodeSchema, "The value for the field 'StartAt' must be a string", location+"/StartAt")
	} else if _, found := states[startAt]; !found {
		v.add(CodeTransition, "Missing 'Next' target: "+startAt, location+"/StartAt")
	}

	for _, name := range slices.Sorted(maps.Keys(states)) {
		at := location + "/States/" + name

		state, ok := states[name].(map[string]any)
		if !ok {
			v.add(CodeSchema, "The value for the state must be an object", at)

			continue
		}

		v.state(state, states, at, language)
	}
}

// language is the query language of a state at location whose parent's is
// parent. ok is false when the state's QueryLanguage is refused.
func (v *validator) language(state map[string]any, location, parent string) (string, bool) {
	ql, set := state["QueryLanguage"]
	if !set {
		return parent, true
	}

	switch ql {
	case JSONata:
		return JSONata, true
	case JSONPath:
		if v.top == JSONata {
			v.add(CodeSchema, "'QueryLanguage' can not be 'JSONPath' if set to 'JSONata' for whole state machine", location)

			return "", false
		}

		return JSONPath, true
	default:
		v.add(CodeSchema, "The value for the field 'QueryLanguage' must be one of [JSONPath, JSONata]",
			location+"/QueryLanguage")

		return "", false
	}
}

// stateTypes are the values of a state's Type, in the order AWS lists them.
var stateTypes = []string{"Task", "Wait", "Pass", "Succeed", "Fail", "Choice", "Parallel", "Map"}

// state checks one state at location. states are its siblings, the targets
// its transitions may name.
func (v *validator) state(state, states map[string]any, location, language string) {
	language, ok := v.language(state, location, language)
	if !ok {
		return
	}

	if !v.required(state, location, "Type") {
		return
	}

	kind, _ := state["Type"].(string)
	if !slices.Contains(stateTypes, kind) {
		v.add(CodeSchema, "The field 'Type' should have one of these values: ["+strings.Join(stateTypes, ", ")+"]",
			location+"/Type")

		return
	}

	switch kind {
	case typeChoice:
		v.choice(state, states, location)
	case typeFail, typeSucceed:
	default:
		v.transition(state, states, location)
	}

	v.catchers(state, states, location)

	if language == JSONPath {
		for _, field := range []string{"Parameters", "ResultSelector", "ItemSelector", "Assign"} {
			if template, ok := state[field]; ok {
				v.template(template, location+"/"+field)
			}
		}
	}

	switch kind {
	case typeWait:
		v.wait(state, location, language)
	case typeTask:
		v.task(state, location, language)
	case typeParallel:
		v.parallel(state, location)
	case typeMap:
		v.mapState(state, location)
	default:
	}

	if fault, parse := retryFault(state); fault != "" && (v.fault == "" || parse && !v.parseFault) {
		v.fault, v.parseFault = fault, parse
	}
}

// retryLimits are the bounds of a retrier's integer fields, in the order
// LocalStack builds them, and the ValueError it raises for a value outside.
var retryLimits = []struct {
	field    string
	min, max float64
	message  string
}{
	{"IntervalSeconds", 1, 99999999, "IntervalSeconds value MUST be a positive integer between 1 and 99999999, got '%s'."},
	{"MaxAttempts", 0, 99999999, "MaxAttempts value MUST be a positive integer between 0 and 99999999, got '%s'."},
	{"MaxDelaySeconds", 1, 31622401, "MaxDelaySeconds value MUST be a positive integer between 1 and 31622401, got '%s'."},
}

// retryFault is what LocalStack raises building the first retrier of state
// with a field out of its bounds, or "". It is a ValueError's argument, or,
// when parse is set, the text of a negative MaxAttempts, which the parser
// refuses because an INT has no sign. Unbounded retry fields would let a
// retry loop run without ever waiting.
func retryFault(state map[string]any) (fault string, parse bool) {
	retry, _ := state["Retry"].([]any)

	for _, r := range retry {
		retrier, _ := r.(map[string]any)

		if n, ok := retrier["MaxAttempts"].(float64); ok && n < 0 {
			return pyNumber(n), true
		}

		for _, l := range retryLimits {
			n, ok := retrier[l.field].(float64)
			if ok && (n < l.min || n > l.max) {
				return fmt.Sprintf(l.message, pyNumber(n)), false
			}
		}

		if rate, ok := retrier["BackoffRate"].(float64); ok && rate < 1 {
			return "The value of BackoffRate MUST be greater than or equal to 1.0, got '" + pyFloat(rate) + "'.", false
		}
	}

	return "", false
}

// maxAttemptsToken finds the MaxAttempts values of a definition.
var maxAttemptsToken = regexp.MustCompile(`"MaxAttempts"\s*:\s*(-?[0-9][0-9.eE+-]*)`)

// parserErrorMessage is the InvalidDefinition message of LocalStack's parser
// refusing the number text where MaxAttempts expects an INT: its line and
// column, the offending text and what was expected.
func parserErrorMessage(text, definition string) string {
	line, column := 1, 0

	for _, m := range maxAttemptsToken.FindAllStringSubmatchIndex(definition, -1) {
		if definition[m[2]:m[3]] != text {
			continue
		}

		before := definition[:m[2]]
		line += strings.Count(before, "\n")
		column = len([]rune(before[strings.LastIndex(before, "\n")+1:]))

		break
	}

	return "ASLParserException line " + strconv.Itoa(line) + ":" + strconv.Itoa(column) + ", at " + text +
		", mismatched input '" + text + "' expecting INT"
}

// pyNumber is a JSON number as Python prints it once parsed: a whole number
// as an integer.
func pyNumber(n float64) string {
	if n == math.Trunc(n) && math.Abs(n) < 1e15 {
		return strconv.FormatInt(int64(n), 10)
	}

	return strconv.FormatFloat(n, 'g', -1, 64)
}

// transition checks that a state that moves on either names its Next, which
// must be a state, or ends the machine.
func (v *validator) transition(state, states map[string]any, location string) {
	next, hasNext := state["Next"]
	end, _ := state["End"].(bool)

	switch {
	case hasNext && end, !hasNext && !end:
		v.add(CodeSchema, "Exactly one of the fields [Next, End] must be set", location)
	case hasNext:
		v.target(next, states, location+"/Next")
	default:
	}
}

// target checks that next names one of states.
func (v *validator) target(next any, states map[string]any, location string) {
	name, ok := next.(string)
	if !ok {
		v.add(CodeSchema, "The value for the field 'Next' must be a string", location)

		return
	}

	if _, found := states[name]; !found {
		v.add(CodeTransition, "Missing 'Next' target: "+name, location)
	}
}

// choice checks a Choice state's rules and its Default.
func (v *validator) choice(state, states map[string]any, location string) {
	if !v.required(state, location, "Choices") {
		return
	}

	choices, ok := state["Choices"].([]any)

	switch {
	case !ok:
		v.add(CodeSchema, "The value for the field 'Choices' must be an array", location+"/Choices")
	case len(choices) == 0:
		v.add(CodeSchema, "Value cannot be empty", location+"/Choices")
	default:
	}

	for i, choice := range choices {
		at := location + "/Choices[" + strconv.Itoa(i) + "]"

		rule, ok := choice.(map[string]any)
		if !ok {
			v.add(CodeSchema, "The value for the choice rule must be an object", at)

			continue
		}

		if v.required(rule, at, "Next") {
			v.target(rule["Next"], states, at+"/Next")
		}
	}

	if def, ok := state["Default"]; ok {
		v.target(def, states, location+"/Default")
	}
}

// catchers checks that each Catch names a state to go to.
func (v *validator) catchers(state, states map[string]any, location string) {
	catch, ok := state["Catch"].([]any)
	if !ok {
		return
	}

	for i, c := range catch {
		at := location + "/Catch[" + strconv.Itoa(i) + "]"

		catcher, ok := c.(map[string]any)
		if !ok {
			v.add(CodeSchema, "The value for the catcher must be an object", at)

			continue
		}

		if v.required(catcher, at, "Next") {
			v.target(catcher["Next"], states, at+"/Next")
		}
	}
}

// template checks the fields of a JSONPath payload template: a field whose
// name ends in ".$" takes a JSONPath or an intrinsic function call. location
// is the template's own field, where AWS reports a fault anywhere inside it.
func (v *validator) template(value any, location string) {
	switch t := value.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(t)) {
			if strings.HasSuffix(key, ".$") {
				text, ok := t[key].(string)
				if !ok || !validPathOrIntrinsic(text) {
					v.add(CodeSchema, "The value for the field '"+key+
						"' must be a valid JSONPath or a valid intrinsic function call", location)
				}

				continue
			}

			v.template(t[key], location)
		}
	case []any:
		for _, item := range t {
			v.template(item, location)
		}
	default:
	}
}

// validPathOrIntrinsic reports whether text is a reference a JSONPath
// template may hold: a path into the input ($), the context object ($$) or a
// variable ($name), or an intrinsic function call.
func validPathOrIntrinsic(text string) bool {
	if strings.HasPrefix(text, "States.") {
		return validIntrinsic(text)
	}

	return strings.HasPrefix(text, "$")
}

// rfc3339 is the form a Wait state's Timestamp takes: date, "T", time with
// optional fractional seconds, and "Z" or an offset.
var rfc3339 = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})$`)

// wait checks a Wait state's literal Timestamp. In a JSONata state the field
// may hold an expression instead, read when the state runs.
func (v *validator) wait(state map[string]any, location, language string) {
	timestamp, ok := state["Timestamp"].(string)
	if !ok || (language == JSONata && isJSONataExpression(timestamp)) {
		return
	}

	_, err := time.Parse(time.RFC3339Nano, timestamp)
	if !rfc3339.MatchString(timestamp) || err != nil {
		v.add(CodeSchema, "String does not match RFC3339 timestamp", location+"/Timestamp")
	}
}

// isJSONataExpression reports whether text is a JSONata expression, "{% ... %}".
func isJSONataExpression(text string) bool {
	return strings.HasPrefix(text, "{%") && strings.HasSuffix(text, "%}") && len(text) >= len("{%%}")
}

// task checks a Task state's Resource and Credentials.
func (v *validator) task(state map[string]any, location, language string) {
	if !v.required(state, location, "Resource") {
		return
	}

	resource, ok := state["Resource"].(string)
	if !ok {
		v.add(CodeSchema, "The value for the field 'Resource' must be a string", location+"/Resource")

		return
	}

	v.resource(resource, location+"/Resource")

	if creds, ok := state["Credentials"]; ok {
		obj, _ := creds.(map[string]any)

		_, roleArn := obj["RoleArn"]
		_, rolePath := obj["RoleArn.$"]

		if !roleArn && (!rolePath || language != JSONPath) {
			v.add(CodeSchema, "The field 'RoleArn' is required but was missing", location+"/Credentials")
		}
	}
}

// resourceFields is the number of colon-separated fields of an integration's
// Resource: arn:<partition>:states:::<service>:<action>.
const resourceFields = 7

// resource checks a Task's Resource ARN: an optimized integration AWS does
// not recognize, and what an EXPRESS machine may not run.
func (v *validator) resource(resource, location string) {
	parts := strings.SplitN(resource, ":", resourceFields)
	if len(parts) < 6 || parts[0] != "arn" || parts[2] != "states" {
		return
	}

	if parts[3] != "" && parts[4] != "" && parts[5] == "activity" {
		if v.opts.Express {
			v.add(CodeSchema, "Express state machine does not support Activity ARN", location)
		}

		return
	}

	if parts[3] != "" || parts[4] != "" || len(parts) < 7 {
		return
	}

	// arn:<partition>:states:::<service>:<action>[.<pattern>]
	service, action := parts[5], parts[6]

	base, pattern, _ := strings.Cut(action, ".")
	if actions, known := integrations[service]; known && !slices.Contains(actions, base) {
		v.add(CodeSchema, "The resource provided "+resource+" is not recognized. The value is not a valid "+
			"resource ARN, or the resource is not available in this region.", location)

		return
	}

	if !v.opts.Express {
		return
	}

	switch {
	case pattern == "waitForTaskToken":
		// AWS's text ends in a space here, and in no other.
		v.add(CodeSchema, "Express state machine does not support '.waitForTaskToken' service integration ", location)
	case pattern == "sync" || strings.HasPrefix(pattern, "sync:"):
		v.add(CodeSchema, "Express state machine does not support '.sync' service integration", location)
	default:
	}
}

// integrations lists, per service of an optimized integration, the actions AWS
// recognizes. A service missing here is not checked.
var integrations = map[string][]string{
	"dynamodb": {"getItem", "putItem", "updateItem", "deleteItem"},
}

// parallel checks a Parallel state's branches, each a state machine body whose
// states default to the whole machine's query language.
func (v *validator) parallel(state map[string]any, location string) {
	if !v.required(state, location, "Branches") {
		return
	}

	branches, ok := state["Branches"].([]any)

	switch {
	case !ok:
		v.add(CodeSchema, "The value for the field 'Branches' must be an array", location+"/Branches")
	case len(branches) == 0:
		v.add(CodeSchema, "Value cannot be empty", location+"/Branches")
	default:
	}

	for i, branch := range branches {
		at := location + "/Branches[" + strconv.Itoa(i) + "]"

		obj, ok := branch.(map[string]any)
		if !ok {
			v.add(CodeSchema, "The value for the branch must be an object", at)

			continue
		}

		v.machine(obj, at, v.top)
	}
}

// mapState checks a Map state's processor, ItemProcessor or the older
// Iterator.
func (v *validator) mapState(state map[string]any, location string) {
	if label, ok := state["Label"].(string); ok && v.fault == "" {
		v.fault = labelFault(label)
	}

	field := "ItemProcessor"
	if _, ok := state[field]; !ok {
		field = "Iterator"
	}

	processor, ok := state[field]
	if !ok {
		v.add(CodeSchema, "These fields are required: [ItemProcessor]", location)

		return
	}

	obj, ok := processor.(map[string]any)
	if !ok {
		v.add(CodeSchema, "The value for the field '"+field+"' must be an object", location+"/"+field)

		return
	}

	v.machine(obj, location+"/"+field, v.top)
}
