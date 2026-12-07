package stepfunctions_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// TestLifecycle creates, describes, updates, publishes, aliases and deletes a
// state machine, the round trip an application makes.
func TestLifecycle(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))

	created := c.create("orders", obj{kTags: []obj{{kKey: "team", kValue: "a"}}})
	arn := str(t, created[kStateMachineArn])
	require.Equal(t, arnPrefix+"orders", arn)
	require.NotContains(t, created, kStateMachineVersionArn)

	described := c.ok(opDescribe, obj{kStateMachineArn: arn})
	require.Equal(t, "orders", described[kName])
	require.Equal(t, "ACTIVE", described["status"])
	require.JSONEq(t, passResult, str(t, described[kDefinition]))
	require.Equal(t, "STANDARD", described[kType])
	require.Equal(t, obj{kLevel: "OFF", kIncludeExecutionData: false}, described[kLoggingConfiguration])
	require.Equal(t, obj{"enabled": false}, described["tracingConfiguration"])
	require.NotContains(t, described, kRevisionID)

	next := `{"StartAt":"W","States":{"W":{"Type":"Wait","Seconds":1,"Next":"E"},"E":{"Type":"Succeed"}}}`
	updated := c.ok(opUpdate, obj{kStateMachineArn: arn, kDefinition: next, kPublish: true, kVersionDescription: "v1"})
	revision := updated[kRevisionID]
	require.NotEmpty(t, revision)
	require.Equal(t, arn+":1", updated[kStateMachineVersionArn])

	described = c.ok(opDescribe, obj{kStateMachineArn: arn})
	require.Equal(t, next, described[kDefinition])
	require.Equal(t, revision, described[kRevisionID])

	version := c.ok(opDescribe, obj{kStateMachineArn: arn + ":1"})
	require.Equal(t, "v1", version[kDescription])
	require.Equal(t, next, version[kDefinition])

	// Publishing the same revision again answers with the same version.
	published := c.ok(opPublish, obj{kStateMachineArn: arn, kRevisionID: revision})
	require.Equal(t, arn+":1", published[kStateMachineVersionArn])

	alias := c.ok(opCreateAlias, obj{kName: aliasLive, kRoutingConfiguration: []obj{
		{kStateMachineVersionArn: arn + ":1", kWeight: 100},
	}})
	aliasARN := alias[kStateMachineAliasArn]
	require.Equal(t, arn+":live", aliasARN)

	describedAlias := c.ok(opDescribeAlias, obj{kStateMachineAliasArn: aliasARN})
	require.Equal(t, aliasLive, describedAlias[kName])
	require.Len(t, list(t, describedAlias, kRoutingConfiguration), 1)

	tags := c.ok(opListTags, obj{kResourceArn: arn})
	require.Equal(t, []any{"team"}, field(list(t, tags, kTags), kKey))

	c.ok(opDelete, obj{kStateMachineArn: arn})
	c.fail(opDescribe, obj{kStateMachineArn: arn}, "StateMachineDoesNotExist",
		"State Machine Does Not Exist: '"+arn+"'")
	c.fail(opDescribe, obj{kStateMachineArn: arn + ":1"}, "StateMachineDoesNotExist", "")
	c.fail(opDescribeAlias, obj{kStateMachineAliasArn: aliasARN}, "ResourceNotFound", "")
	require.Empty(t, list(t, c.ok(opList, obj{}), "stateMachines"))
}

// TestCreateIdempotent answers a create that repeats name, definition, type,
// logging and tracing with the machine there is, and refuses one that changes
// any of them.
func TestCreateIdempotent(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))

	first := c.create("m", nil)
	again := c.create("m", obj{kRoleArn: "arn:aws:iam::000000000000:role/other"})
	require.Equal(t, first, again)

	c.fail(opCreate, obj{kName: "m", kDefinition: passResult + " ", kRoleArn: role}, "StateMachineAlreadyExists",
		"State Machine Already Exists: '"+arnPrefix+"m'")
	c.fail(opCreate, obj{kName: "m", kDefinition: passResult, kRoleArn: role, kType: express},
		"StateMachineAlreadyExists", "")
}

// TestCreateRefuses holds the errors of CreateStateMachine, with AWS's texts.
func TestCreateRefuses(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))

	c.fail(opCreate, obj{kName: "m", kDefinition: passResult, kRoleArn: role, kVersionDescription: "d"},
		"ValidationException", "Version description can only be set when publish is true")
	c.fail(opCreate, obj{kName: "bad name", kDefinition: passResult, kRoleArn: role}, "InvalidName",
		"Invalid Name: 'bad name'")
	c.fail(opCreate, obj{kName: "m", kDefinition: `{"StartAt":"S"}`, kRoleArn: role}, "InvalidDefinition",
		"Invalid State Machine Definition: 'SCHEMA_VALIDATION_FAILED: These fields are required: [States] at /'")
	c.fail(opCreate, obj{
		kName: "m", kRoleArn: role, kType: express,
		kDefinition: `{"StartAt":"S","States":{"S":{"Type":"Task",` +
			`"Resource":"arn:aws:states:::sqs:sendMessage.waitForTaskToken","End":true}}}`,
	}, "InvalidDefinition", "Invalid State Machine Definition: 'SCHEMA_VALIDATION_FAILED: Express state machine does "+
		"not support '.waitForTaskToken' service integration  at /States/S/Resource'")
	c.fail(opCreate, obj{
		kName: "m", kDefinition: passResult, kRoleArn: role,
		kLoggingConfiguration: obj{kLevel: levelAll},
	}, "InvalidLoggingConfiguration", "Invalid Logging Configuration: Must specify exactly one Log Destination.")
	c.fail(opCreate, obj{
		kName: "m", kDefinition: passResult, kRoleArn: role,
		kLoggingConfiguration: obj{kLevel: levelAll, kDestinations: []obj{logDestination("missing")}},
	}, "InvalidLoggingConfiguration", "Invalid Logging Configuration: Log Destination not found.")
}

// logDestination is a destination naming the log group name.
func logDestination(name string) obj {
	return obj{"cloudWatchLogsLogGroup": obj{
		"logGroupArn": "arn:aws:logs:us-east-1:000000000000:log-group:" + name + ":*",
	}}
}

// TestLoggingChecksTheLogGroup creates the validation stream in the log group
// a logging configuration names, so a group that exists passes, twice.
func TestLoggingChecksTheLogGroup(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))
	c.logs("CreateLogGroup", obj{kLogGroupName: logGroup})

	logging := obj{kLevel: levelAll, kIncludeExecutionData: true, kDestinations: []any{logDestination(logGroup)}}
	c.create("a", obj{kLoggingConfiguration: logging})
	arn := c.create("b", obj{kLoggingConfiguration: logging})[kStateMachineArn]

	streams := c.logs("DescribeLogStreams", obj{kLogGroupName: "sfn"})
	require.Equal(t, []any{"log_stream_created_by_aws_to_validate_log_delivery_subscriptions"},
		field(list(t, streams, "logStreams"), "logStreamName"))

	described := c.ok(opDescribe, obj{kStateMachineArn: arn})
	require.Equal(t, logging, described[kLoggingConfiguration])
}

// TestARNChecks refuses an ARN that is not a state machine's or an alias's.
func TestARNChecks(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))

	c.fail(opDescribe, obj{kStateMachineArn: "not-an-arn"}, "InvalidArn", "Invalid Arn: 'Invalid ARN prefix: not-an-arn'")
	c.fail(opDescribe, obj{kStateMachineArn: "arn:aws:states:us-east-1:0:stateMachine:m"}, "InvalidArn",
		"Invalid arn: 'arn:aws:states:us-east-1:0:stateMachine:m'")
	c.fail(opDescribeAlias, obj{kStateMachineAliasArn: arnPrefix + "m"}, "InvalidArn", "")
	c.ok(opDelete, obj{kStateMachineArn: arnPrefix + "missing"})
	c.ok(opDescribe, obj{kStateMachineArn: c.create("a.b-c_d", nil)[kStateMachineArn]})
}

// TestUpdate starts a revision only when something changes, and refuses an
// update that names nothing.
func TestUpdate(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))
	arn := c.create("m", nil)[kStateMachineArn]

	c.fail(opUpdate, obj{kStateMachineArn: arn}, "MissingRequiredParameter",
		"Either the definition, the role ARN, the LoggingConfiguration, or the TracingConfiguration must be specified")
	c.fail(opUpdate, obj{kStateMachineArn: arnPrefix + "missing", kRoleArn: role}, "StateMachineDoesNotExist", "")

	// The same definition written differently is no change.
	same := c.ok(opUpdate, obj{kStateMachineArn: arn, kDefinition: strings.ReplaceAll(passResult, ":", " : ")})
	require.NotContains(t, same, kRevisionID)

	changed := c.ok(opUpdate, obj{kStateMachineArn: arn, kRoleArn: role + "2"})
	require.NotEmpty(t, changed[kRevisionID])

	again := c.ok(opUpdate, obj{kStateMachineArn: arn, kRoleArn: role + "2"})
	require.Equal(t, changed[kRevisionID], again[kRevisionID])

	c.fail(opPublish, obj{kStateMachineArn: arn, kRevisionID: "other"}, "ConflictException",
		fmt.Sprintf("Failed to publish the State Machine version for revision other. "+
			"The current State Machine revision is %s.", changed[kRevisionID]))
}

// TestPublishInitialRevision publishes a machine no update has changed under
// the revision id INITIAL, and refuses INITIAL once an update has given it a
// revision.
func TestPublishInitialRevision(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))
	arn := c.createARN("m", nil)

	c.fail(opPublish, obj{kStateMachineArn: arn, kRevisionID: "other"}, "ConflictException",
		"Failed to publish the State Machine version for revision other. The current State Machine revision is INITIAL.")

	first := c.ok(opPublish, obj{kStateMachineArn: arn, kRevisionID: "INITIAL"})
	require.Equal(t, arn+":1", first[kStateMachineVersionArn])

	revision := c.ok(opUpdate, obj{kStateMachineArn: arn, kRoleArn: role + "2"})[kRevisionID]
	c.fail(opPublish, obj{kStateMachineArn: arn, kRevisionID: "INITIAL"}, "ConflictException",
		fmt.Sprintf("Failed to publish the State Machine version for revision INITIAL. "+
			"The current State Machine revision is %s.", revision))
}

// TestAliasStaysOnItsMachine refuses to route an alias to another machine's
// version, so deleting that machine leaves the alias as it was.
func TestAliasStaysOnItsMachine(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))
	m1 := c.createARN("m1", obj{kPublish: true})
	m2 := c.createARN("m2", obj{kPublish: true})

	aliasARN := c.ok(opCreateAlias, obj{kName: aliasLive, kRoutingConfiguration: []obj{
		{kStateMachineVersionArn: m1 + ":1", kWeight: 100},
	}})[kStateMachineAliasArn]

	c.fail(opUpdateAlias, obj{kStateMachineAliasArn: aliasARN, kRoutingConfiguration: []obj{
		{kStateMachineVersionArn: m2 + ":1", kWeight: 100},
	}}, "ValidationException", "Routing configuration must contain state machine version ARNs of the same "+
		"state machine. Received: ["+m2+":1]")

	c.ok(opDelete, obj{kStateMachineArn: m2})

	described := c.ok(opDescribeAlias, obj{kStateMachineAliasArn: aliasARN})
	require.Equal(t, []any{m1 + ":1"}, field(list(t, described, kRoutingConfiguration), kStateMachineVersionArn))
}

// TestVersions numbers versions without reusing a number, lists them newest
// first and refuses to delete one an alias routes to.
func TestVersions(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))
	arn := c.createARN("m", obj{kPublish: true})

	c.ok(opUpdate, obj{kStateMachineArn: arn, kRoleArn: role + "2", kPublish: true})
	c.ok(opDeleteVersion, obj{kStateMachineVersionArn: arn + ":2"})
	c.ok(opUpdate, obj{kStateMachineArn: arn, kRoleArn: role + "3"})
	third := c.ok(opPublish, obj{kStateMachineArn: arn})
	require.Equal(t, arn+":3", third[kStateMachineVersionArn])

	versions := c.ok(opListVersions, obj{kStateMachineArn: arn})
	require.Equal(t, []any{arn + ":3", arn + ":1"},
		field(list(t, versions, "stateMachineVersions"), kStateMachineVersionArn))

	c.ok(opCreateAlias, obj{kName: "a", kRoutingConfiguration: []obj{{kStateMachineVersionArn: arn + ":1", kWeight: 100}}})
	c.fail(opDeleteVersion, obj{kStateMachineVersionArn: arn + ":1"}, "ConflictException",
		"Version to be deleted must not be referenced by an alias. Current list of aliases referencing this version: [a]")
	c.fail(opListVersions, obj{kStateMachineArn: arn + ":1"}, "InvalidArn", "Invalid arn: "+arn+":1")
}

// TestAliasChecks holds the validation of an alias's name and routing.
func TestAliasChecks(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))
	arn := c.createARN("m", obj{kPublish: true})
	c.ok(opUpdate, obj{kStateMachineArn: arn, kRoleArn: role + "2", kPublish: true})

	v1, v2 := arn+":1", arn+":2"
	routes := func(pairs ...any) []obj {
		out := []obj{}
		for i := 0; i < len(pairs); i += 2 {
			out = append(out, obj{kStateMachineVersionArn: pairs[i], kWeight: pairs[i+1]})
		}

		return out
	}

	pattern := "Member must satisfy regular expression pattern: " + `^(?=.*[a-zA-Z_\-\.])[a-zA-Z0-9_\-\.]+$`
	refused := func(name, constraint string) string {
		return "1 validation error detected: Value '" + name + "' at 'name' failed to satisfy constraint: " + constraint
	}

	for name, message := range map[string]string{
		"123":                   refused("123", pattern),
		"ALIAS@":                refused("ALIAS@", pattern),
		strings.Repeat("A", 81): refused(strings.Repeat("A", 81), "Member must have length less than or equal to 80"),
	} {
		c.fail(opCreateAlias, obj{kName: name, kRoutingConfiguration: routes(v1, 100)}, "ValidationException", message)
	}

	for _, tc := range []struct {
		routes  []obj
		message string
	}{
		{routes(v1, 50, v2, 30, arn+":3", 20), "1 validation error detected: Value '[RoutingConfigurationListItem(" +
			"stateMachineVersionArn=" + v1 + ", weight=50), RoutingConfigurationListItem(stateMachineVersionArn=" + v2 +
			", weight=30), RoutingConfigurationListItem(stateMachineVersionArn=" + arn + ":3, weight=20)]' at " +
			"'routingConfiguration' failed to satisfy constraint: Member must have length less than or equal to 2"},
		{routes(v1, 50, v1, 50), "Routing configuration must contain distinct state machine version ARNs. " +
			"Received: [" + v1 + ", " + v1 + "]"},
		{routes(v1, 101), "1 validation error detected: Value '101' at 'routingConfiguration.1.member.weight' " +
			"failed to satisfy constraint: Member must have value less than or equal to 100"},
		{routes(v1, 70, v2, 29), "Sum of routing configuration weights must equal 100. Received: [70, 29]"},
		{routes(arn, 100), "Routing configuration must contain state machine version ARNs. Received: [" + arn + "]"},
		{routes(), "1 validation error detected: Value '[]' at 'routingConfiguration' failed to satisfy constraint: " +
			"Member must have length greater than or equal to 1"},
	} {
		c.fail(opCreateAlias, obj{kName: "a", kRoutingConfiguration: tc.routes}, "ValidationException", tc.message)
	}

	aliasARN := c.ok(opCreateAlias, obj{kName: "a", kRoutingConfiguration: routes(v1, 60, v2, 40)})[kStateMachineAliasArn]
	c.ok(opCreateAlias, obj{kName: "a", kRoutingConfiguration: routes(v1, 60, v2, 40)})
	c.fail(opCreateAlias, obj{kName: "a", kRoutingConfiguration: routes(v1, 100)}, "ConflictException",
		"Failed to create alias because an alias with the same name and a different routing configuration already exists.")

	c.fail(opUpdateAlias, obj{kStateMachineAliasArn: aliasARN}, "MissingRequiredParameter",
		"Either the description or the RoutingConfiguration must be specified")
	c.ok(opUpdateAlias, obj{kStateMachineAliasArn: aliasARN, kDescription: "d", kRoutingConfiguration: routes(v2, 100)})
	described := c.ok(opDescribeAlias, obj{kStateMachineAliasArn: aliasARN})
	require.Equal(t, "d", described[kDescription])
	require.Equal(t, []any{v2}, field(list(t, described, kRoutingConfiguration), kStateMachineVersionArn))

	c.ok(opDeleteAlias, obj{kStateMachineAliasArn: aliasARN})
	c.ok(opDeleteAlias, obj{kStateMachineAliasArn: aliasARN})
	c.fail(opUpdateAlias, obj{kStateMachineAliasArn: aliasARN, kDescription: "d"}, "ResourceNotFound",
		"Request references a resource that does not exist.")
}

// TestPaging pages state machines in name order and aliases oldest first, and
// refuses a page size over 1000 and an alias token that starts no page.
func TestPaging(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))

	for _, name := range []string{"c", "a", "e", "b", "d"} {
		c.create(name, obj{kPublish: true})
	}

	var names []any

	token := any(nil)
	for {
		body := obj{kMaxResults: 2}
		if token != nil {
			body[kNextToken] = token
		}

		out := c.ok(opList, body)
		names = append(names, field(list(t, out, "stateMachines"), kName)...)

		if token = out[kNextToken]; token == nil {
			break
		}
	}

	require.Equal(t, []any{"a", "b", "c", "d", "e"}, names)

	c.fail(opList, obj{kMaxResults: 1001}, "ValidationException", "1 validation error detected: Value '1001' at "+
		"'maxResults' failed to satisfy constraint: Member must have value less than or equal to 1000")

	c.ok(opCreateAlias, obj{
		kName: "x", kRoutingConfiguration: []obj{{kStateMachineVersionArn: arnPrefix + "a:1", kWeight: 100}},
	})
	c.fail(opListAliases, obj{kStateMachineArn: arnPrefix + "a", kNextToken: "nope"}, "InvalidToken",
		"Invalid Token: 'Invalid token'")
	aliases := c.ok(opListAliases, obj{kStateMachineArn: arnPrefix + "a"})
	require.Equal(t, []any{arnPrefix + "a:x"}, field(list(t, aliases, "stateMachineAliases"), kStateMachineAliasArn))
}

// TestTags keeps tags in the order first set and tags only a state machine.
func TestTags(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))
	arn := c.createARN("m", obj{kPublish: true})

	c.ok(opTag, obj{kResourceArn: arn, kTags: []obj{{kKey: "a", kValue: "1"}, {kKey: "b", kValue: "2"}}})
	c.ok(opTag, obj{kResourceArn: arn, kTags: []obj{{kKey: "a", kValue: "3"}, {kKey: "c", kValue: "4"}}})
	c.ok(opUntag, obj{kResourceArn: arn, kTagKeys: []string{"b", "missing"}})

	tags := list(t, c.ok(opListTags, obj{kResourceArn: arn}), kTags)
	require.Equal(t, []any{"a", "c"}, field(tags, kKey))
	require.Equal(t, []any{"3", "4"}, field(tags, kValue))

	c.fail(opTag, obj{kResourceArn: arn + ":1", kTags: []obj{{kKey: "a", kValue: "1"}}}, "ResourceNotFound",
		"Resource not found: '"+arn+":1'")

	c.fail(opTag, obj{kResourceArn: arn, kTags: []obj{{kKey: "a", kValue: "1"}, {kKey: "", kValue: "2"}}},
		"ValidationException", "1 validation error detected: Value '' at 'tags.2.member.key' failed to satisfy "+
			"constraint: Member must have length greater than or equal to 1")
	c.fail(opUntag, obj{kResourceArn: arn, kTagKeys: []string{""}}, "ValidationException",
		"1 validation error detected: Value '' at 'tagKeys.1.member' failed to satisfy constraint: "+
			"Member must have length greater than or equal to 1")
}

// TestValidateDefinition answers ValidateStateMachineDefinition as AWS's
// snapshots show.
func TestValidateDefinition(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))

	out := c.ok(opValidate, obj{kDefinition: passResult})
	require.Equal(t, obj{"result": "OK", "diagnostics": []any{}, "truncated": false}, out)

	out = c.ok(opValidate, obj{kDefinition: " ", kType: "STANDARD"})
	require.Equal(t, []any{obj{
		kSeverity: levelError, kCode: "SCHEMA_VALIDATION_FAILED",
		kMessage: "Definition must be a valid JSON object",
	}}, out["diagnostics"])

	out = c.ok(opValidate, obj{kDefinition: "not a definition"})
	location := `[Source: (String)"not a definition"; line: 1, column: 4]`
	require.Equal(t, []any{obj{
		kSeverity: levelError, kCode: "INVALID_JSON_DESCRIPTION", "location": location,
		kMessage: "Unrecognized token 'not': was expecting (JSON String, Number, Array, Object or token 'null', " +
			"'true' or 'false')\n at " + location,
	}}, out["diagnostics"])

	out = c.ok(opValidate, obj{kDefinition: "{}"})
	require.Equal(t, "FAIL", out["result"])
	require.Equal(t, []any{obj{
		kSeverity: levelError, kCode: "SCHEMA_VALIDATION_FAILED", "location": "/",
		kMessage: "These fields are required: [States, StartAt]",
	}}, out["diagnostics"])
}

// TestJSONataStored stores a JSONata definition as written.
func TestJSONataStored(t *testing.T) {
	c := newClient(t, stepfunctions.New(nil))

	definition := `{"QueryLanguage":"JSONata","StartAt":"P","States":{"P":{"Type":"Pass",` +
		`"Output":"{% $states.input.x + 1 %}","Assign":{"v":"{% $states.input %}"},"End":true}}}`
	arn := c.ok(opCreate, obj{kName: "j", kDefinition: definition, kRoleArn: role})[kStateMachineArn]
	require.Equal(t, definition, c.ok(opDescribe, obj{kStateMachineArn: arn})[kDefinition])

	// One state of a JSONPath machine may be JSONata.
	stateLevel := `{"StartAt":"P","States":{"P":{"Type":"Pass","QueryLanguage":"JSONata",` +
		`"Output":"{% $states.input.x %}","End":true}}}`
	arn = c.ok(opCreate, obj{kName: "s", kDefinition: stateLevel, kRoleArn: role})[kStateMachineArn]
	require.Equal(t, stateLevel, c.ok(opDescribe, obj{kStateMachineArn: arn})[kDefinition])

	c.fail(opCreate, obj{
		kName: "k", kRoleArn: role,
		kDefinition: `{"QueryLanguage":"JSONata","StartAt":"P",` +
			`"States":{"P":{"Type":"Pass","QueryLanguage":"JSONPath","End":true}}}`,
	}, "InvalidDefinition", "Invalid State Machine Definition: 'SCHEMA_VALIDATION_FAILED: 'QueryLanguage' can not be "+
		"'JSONPath' if set to 'JSONata' for whole state machine at /States/P'")
}
