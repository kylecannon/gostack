package asl_test

import (
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
	"github.com/stretchr/testify/require"
)

// pass is a one-state machine around state, a json object.
func pass(state string) string {
	return `{"StartAt":"S","States":{"S":` + state + `}}`
}

// Test_Validate holds the message of each check against a definition that
// trips it, the texts of AWS's snapshots where there is one.
func Test_Validate(t *testing.T) {
	for name, tc := range map[string]struct {
		definition string
		express    bool
		want       string
	}{
		"empty":         {" ", false, "SCHEMA_VALIDATION_FAILED: Definition must be a valid JSON object"},
		"not an object": {"[]", false, "SCHEMA_VALIDATION_FAILED: Definition must be a valid JSON object"},
		"no fields":     {"{}", false, "SCHEMA_VALIDATION_FAILED: These fields are required: [States, StartAt] at /"},
		"no StartAt":    {`{"States":{}}`, false, "SCHEMA_VALIDATION_FAILED: These fields are required: [StartAt] at /"},
		"bad type": {pass(`{"Type":"Nope","End":true}`), false, "SCHEMA_VALIDATION_FAILED: The field 'Type' should " +
			"have one of these values: [Task, Wait, Pass, Succeed, Fail, Choice, Parallel, Map] at /States/S/Type"},
		"next missing": {
			pass(`{"Type":"Pass","Next":"T"}`), false,
			"MISSING_TRANSITION_TARGET: Missing 'Next' target: T at /States/S/Next",
		},
		"downgrade": {
			`{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Pass","QueryLanguage":"JSONPath","End":true}}}`,
			false, "SCHEMA_VALIDATION_FAILED: 'QueryLanguage' can not be 'JSONPath' if set to 'JSONata' for whole " +
				"state machine at /States/S",
		},
		"timestamp": {
			pass(`{"Type":"Wait","Timestamp":"2016-03-14T01:59:00","End":true}`), false,
			"SCHEMA_VALIDATION_FAILED: String does not match RFC3339 timestamp at /States/S/Timestamp",
		},
		"timestamp expression in JSONPath": {
			pass(`{"Type":"Wait","Timestamp":"{% $now() %}","End":true}`), false,
			"SCHEMA_VALIDATION_FAILED: String does not match RFC3339 timestamp at /States/S/Timestamp",
		},
		"illegal escape": {
			pass(`{"Type":"Pass","Parameters":{"parsed.$":"States.StringToJson('{\\\"a\\\":1}')"},"End":true}`), false,
			"SCHEMA_VALIDATION_FAILED: The value for the field 'parsed.$' must be a valid JSONPath or a valid intrinsic " +
				"function call at /States/S/Parameters",
		},
		"credentials": {
			pass(`{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Credentials":{},"End":true}`), false,
			"SCHEMA_VALIDATION_FAILED: The field 'RoleArn' is required but was missing at /States/S/Credentials",
		},
		"dynamodb query": {
			pass(`{"Type":"Task","Resource":"arn:aws:states:::dynamodb:query","End":true}`), false,
			"SCHEMA_VALIDATION_FAILED: The resource provided arn:aws:states:::dynamodb:query is not recognized. The value " +
				"is not a valid resource ARN, or the resource is not available in this region. at /States/S/Resource",
		},
		"empty branches": {
			pass(`{"Type":"Parallel","Branches":[],"End":true}`), false,
			"SCHEMA_VALIDATION_FAILED: Value cannot be empty at /States/S/Branches",
		},
		"express sync": {
			pass(`{"Type":"Task","Resource":"arn:aws:states:::states:startExecution.sync:2","End":true}`), true,
			"SCHEMA_VALIDATION_FAILED: Express state machine does not support '.sync' service integration at /States/S/Resource",
		},
		"express activity": {
			pass(`{"Type":"Task","Resource":"arn:aws:states:us-east-1:000000000000:activity:a","End":true}`), true,
			"SCHEMA_VALIDATION_FAILED: Express state machine does not support Activity ARN at /States/S/Resource",
		},
		"nested branch": {
			pass(`{"Type":"Parallel","End":true,"Branches":[{"StartAt":"X","States":{}}]}`), false,
			"MISSING_TRANSITION_TARGET: Missing 'Next' target: X at /States/S/Branches[0]/StartAt",
		},
	} {
		t.Run(name, func(t *testing.T) {
			diags := asl.Validate(tc.definition, asl.Options{Express: tc.express})
			require.Len(t, diags, 1, "%v", diags)
			require.Equal(t, tc.want, diags[0].String())
		})
	}
}

// Test_Validate_accepts holds definitions AWS accepts: JSONata expressions
// kept as written, intrinsic calls with legal escapes, a Map's ItemProcessor
// and ItemReader, a JSONPath RoleArn, the same .sync task in a STANDARD
// machine, nested And/Or/Not, Retry and Catch, Parallel branches, SecondsPath,
// and a JSONata state in a JSONPath machine.
func Test_Validate_accepts(t *testing.T) {
	for _, definition := range []string{
		`{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Wait","Timestamp":"{% $t %}","End":true}}}`,
		pass(`{"Type":"Wait","Timestamp":"2016-03-14T01:59:00.123+01:00","End":true}`),
		pass(`{"Type":"Pass","Parameters":{"a.$":"States.Format('x\\'{}\\\\', $.a, States.UUID())",` +
			`"b.$":"$$.Execution.Id","c":[{"d.$":"$.e[0]"}]},"End":true}`),
		pass(`{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","Credentials":{"RoleArn.$":"$.role"},"End":true}`),
		pass(`{"Type":"Task","Resource":"arn:aws:states:::states:startExecution.sync:2","End":true}`),
		pass(`{"Type":"Map","End":true,"ItemProcessor":{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}}}`),
		pass(`{"Type":"Choice","Choices":[{"Variable":"$.a","IsPresent":true,"Next":"S"}],"Default":"S"}`),
		pass(`{"Type":"Choice","Default":"S","Choices":[{"Next":"S","And":[` +
			`{"Variable":"$.a","NumericGreaterThan":1},` +
			`{"Or":[{"Variable":"$.b","StringEquals":"x"},{"Not":{"Variable":"$.c","BooleanEquals":true}}]}]}]}`),
		pass(`{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","End":true,` +
			`"Retry":[{"ErrorEquals":["States.ALL"],"IntervalSeconds":1,"MaxAttempts":2,"BackoffRate":2.0}],` +
			`"Catch":[{"ErrorEquals":["States.TaskFailed"],"ResultPath":"$.error","Next":"S"}]}`),
		pass(`{"Type":"Parallel","End":true,"Branches":[` +
			`{"StartAt":"A","States":{"A":{"Type":"Pass","End":true}}},` +
			`{"StartAt":"B","States":{"B":{"Type":"Succeed"}}}]}`),
		pass(`{"Type":"Map","End":true,"ItemReader":{"Resource":"arn:aws:states:::s3:getObject",` +
			`"ReaderConfig":{"InputType":"CSV","CSVHeaderLocation":"FIRST_ROW"},"Parameters":{"Bucket":"b","Key":"k"}},` +
			`"ItemProcessor":{"ProcessorConfig":{"Mode":"DISTRIBUTED","ExecutionType":"STANDARD"},` +
			`"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}}}`),
		pass(`{"Type":"Wait","SecondsPath":"$.wait","End":true}`),
		// A JSONPath machine with one JSONata state.
		pass(`{"Type":"Pass","QueryLanguage":"JSONata","Output":"{% $states.input.x %}",` +
			`"Assign":{"v":"{% $states.input %}"},"End":true}`),
	} {
		require.Nil(t, asl.Validate(definition, asl.Options{}), definition)
	}
}

// Test_InvalidDefinitionMessage quotes one diagnostic alone and several each.
func Test_InvalidDefinitionMessage(t *testing.T) {
	one := asl.Diagnostic{Code: asl.CodeSchema, Message: "m", Location: "/a"}
	two := asl.Diagnostic{Code: asl.CodeTransition, Message: "n", Location: "/b"}

	require.Equal(t, "Invalid State Machine Definition: 'SCHEMA_VALIDATION_FAILED: m at /a'",
		asl.InvalidDefinitionMessage([]asl.Diagnostic{one}))
	require.Equal(t, "Invalid State Machine Definition: ''SCHEMA_VALIDATION_FAILED: m at /a', "+
		"'MISSING_TRANSITION_TARGET: n at /b''", asl.InvalidDefinitionMessage([]asl.Diagnostic{one, two}))
}

// Test_Validate_invalidJSON quotes a bare word whole, as Jackson does, and
// truncates a long definition in its location.
func Test_Validate_invalidJSON(t *testing.T) {
	diags := asl.Validate("{\n  nope", asl.Options{})
	require.Len(t, diags, 1)
	require.Equal(t, asl.CodeInvalidJSON, diags[0].Code)
	require.Equal(t, "[Source: (String)\"{\n  nope\"; line: 2, column: 7]", diags[0].Location)
	require.True(t, strings.HasPrefix(diags[0].Message, "Unrecognized token 'nope'"), diags[0].Message)

	long := "x" + strings.Repeat(" ", 600)
	diags = asl.Validate(long, asl.Options{})
	require.Contains(t, diags[0].Location, "\"[truncated 101 chars]; line: 1, column: 2]")
}

// FuzzValidate holds that no definition panics Validate, and that a diagnostic
// always has a code and a message.
func FuzzValidate(f *testing.F) {
	for _, seed := range []string{
		"", "{}", "not json", pass(`{"Type":"Pass","End":true}`),
		pass(`{"Type":"Pass","Parameters":{"a.$":"States.Array(States.Array(1, 'x\\'', $.a[?(@.b)]), null)"},"End":true}`),
		pass(`{"Type":"Parallel","End":true,"Branches":[{"StartAt":"X","States":{"X":{"Type":"Map","Iterator":{}}}}]}`),
		`{"QueryLanguage":"JSONata","StartAt":"S","States":{"S":{"Type":"Wait","Timestamp":"{%","End":true}}}`,
	} {
		f.Add(seed, false)
	}

	f.Fuzz(func(t *testing.T, definition string, express bool) {
		for _, d := range asl.Validate(definition, asl.Options{Express: express}) {
			require.NotEmpty(t, d.Code)
			require.NotEmpty(t, d.Message)
		}
	})
}
