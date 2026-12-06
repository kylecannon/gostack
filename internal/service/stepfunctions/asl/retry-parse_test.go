package asl_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
	"github.com/stretchr/testify/require"
)

// retrierAt is a definition whose Task holds retriers, laid out on lines of
// their own so that a field sits at a line and a column past the first.
func retrierAt(retriers string) string {
	return "{\n \"StartAt\":\"S\",\n \"States\":{\"S\":{\"Type\":\"Task\"," +
		"\"Resource\":\"arn:aws:states:::lambda:invoke\",\"End\":true,\n \"Retry\":[" + retriers + "]}}}"
}

// parserFault is the parser's text for token, the first number after a colon
// of definition that reads token.
func parserFault(definition, token string) string {
	at := strings.Index(definition, ":"+token) + 1
	before := definition[:at]
	line := 1 + strings.Count(before, "\n")
	column := len(before) - strings.LastIndex(before, "\n") - 1

	return "line " + strconv.Itoa(line) + ":" + strconv.Itoa(column) + ", at " + token +
		", mismatched input '" + token + "' expecting INT"
}

// Test_Validate_retryParserFaults: an INT field of a retrier given a sign, a
// fraction or an exponent never reaches LocalStack's retrier, because its
// lexer reads the number as a NUMBER and its parser refuses it. The answer
// names the token as written, and the line and column it starts at.
func Test_Validate_retryParserFaults(t *testing.T) {
	for name, tc := range map[string]struct {
		giveRetriers string
		giveToken    string
	}{
		"max attempts negative":       {`{"ErrorEquals":["States.ALL"],"MaxAttempts":-1}`, "-1"},
		"interval negative":           {`{"ErrorEquals":["States.ALL"],"IntervalSeconds":-1}`, "-1"},
		"max delay negative":          {`{"ErrorEquals":["States.ALL"],"MaxDelaySeconds":-1}`, "-1"},
		"max attempts fraction":       {`{"ErrorEquals":["States.ALL"],"MaxAttempts":1.5}`, "1.5"},
		"max attempts whole fraction": {`{"ErrorEquals":["States.ALL"],"MaxAttempts":2.0}`, "2.0"},
		"max attempts exponent":       {`{"ErrorEquals":["States.ALL"],"MaxAttempts":1e1}`, "1e1"},
		"interval fraction":           {`{"ErrorEquals":["States.ALL"],"IntervalSeconds":1.0}`, "1.0"},
		"max attempts negative whole": {`{"ErrorEquals":["States.ALL"],"MaxAttempts":-1.0}`, "-1.0"},
		"after a retrier out of bounds": {
			`{"ErrorEquals":["States.ALL"],"IntervalSeconds":0},{"ErrorEquals":["E"],"MaxAttempts":-1}`, "-1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			definition := retrierAt(tc.giveRetriers)

			diags := asl.Validate(definition, asl.Options{})
			require.Len(t, diags, 1, "%v", diags)
			require.Equal(t, "ASLParserException "+parserFault(definition, tc.giveToken),
				asl.InvalidDefinitionMessage(diags))
		})
	}
}

// Test_Validate_retryParserFaultsListed lists every fault the parser finds, in
// the order of the text, as a Python list, reports them before any other
// fault of the definition, and leaves a Pass state's Parameters alone.
func Test_Validate_retryParserFaultsListed(t *testing.T) {
	definition := "{\n \"StartAt\":\"A\",\n \"States\":{\n" +
		"\"B\":{\"Type\":\"Pass\",\"Next\":\"Nowhere\",\"Parameters\":{\"Retry\":[{\"MaxAttempts\":-5}]}},\n" +
		"\"A\":{\"Type\":\"Task\",\"Resource\":\"arn:aws:states:::lambda:invoke\",\"End\":true,\"Retry\":[\n" +
		"{\"ErrorEquals\":[\"States.ALL\"],\"MaxAttempts\":-1},\n" +
		"{\"ErrorEquals\":[\"E\"],\"MaxDelaySeconds\":2.5}]}}}"

	diags := asl.Validate(definition, asl.Options{})
	require.Len(t, diags, 1, "%v", diags)
	require.Equal(t, "ASLParserException [\""+parserFault(definition, "-1")+"\", \""+
		parserFault(definition, "2.5")+"\"]", asl.InvalidDefinitionMessage(diags))
}

// Test_Validate_retryInParameters: a Pass state whose Parameters happen to
// hold a Retry list is not a retrier.
func Test_Validate_retryInParameters(t *testing.T) {
	definition := pass(`{"Type":"Pass","End":true,"Parameters":{"Retry":[{"MaxAttempts":-5}]}}`)
	require.Empty(t, asl.Validate(definition, asl.Options{}))
}
