package asl_test

import (
	"strconv"
	"strings"
	"sync"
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

// Test_Validate_retryShapedPayload: a payload is a JSON value to LocalStack's
// grammar, so one shaped like a machine, with States holding a state whose
// Retry has a negative MaxAttempts, is no retrier, whichever field holds it.
func Test_Validate_retryShapedPayload(t *testing.T) {
	const payload = `{"States":{"X":{"Retry":[{"MaxAttempts":-1}]}}}`

	for name, giveState := range map[string]string{
		"Result":     `{"Type":"Pass","End":true,"Result":` + payload + `}`,
		"Parameters": `{"Type":"Pass","End":true,"Parameters":` + payload + `}`,
		"ResultSelector": `{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","End":true,` +
			`"ResultSelector":` + payload + `}`,
		"ItemSelector": `{"Type":"Map","End":true,"ItemSelector":` + payload + `,` +
			`"ItemProcessor":{"StartAt":"P","States":{"P":{"Type":"Pass","End":true}}}}`,
		"Arguments": `{"Type":"Task","QueryLanguage":"JSONata","Resource":"arn:aws:states:::lambda:invoke",` +
			`"End":true,"Arguments":` + payload + `}`,
		"Output": `{"Type":"Pass","QueryLanguage":"JSONata","End":true,"Output":` + payload + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			require.Empty(t, asl.Validate(pass(giveState), asl.Options{}))
		})
	}
}

// Test_Validate_retryParserFaultsNested refuses the retriers of the states of
// a Parallel branch and of a Map's processor, which are machines too.
func Test_Validate_retryParserFaultsNested(t *testing.T) {
	const inner = `{"StartAt":"T","States":{"T":{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke",` +
		`"End":true,"Retry":[{"ErrorEquals":["States.ALL"],"MaxAttempts":-1}]}}}`

	for name, giveState := range map[string]string{
		"parallel branch": `{"Type":"Parallel","End":true,"Branches":[` + inner + `]}`,
		"item processor":  `{"Type":"Map","End":true,"ItemProcessor":` + inner + `}`,
		"iterator":        `{"Type":"Map","End":true,"Iterator":` + inner + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			definition := pass(giveState)

			diags := asl.Validate(definition, asl.Options{})
			require.Len(t, diags, 1, "%v", diags)
			require.Equal(t, "ASLParserException "+parserFault(definition, "-1"), asl.InvalidDefinitionMessage(diags))
		})
	}
}

// Test_Validate_retryParserFaultsConcurrent validates from several goroutines
// at once, each with a definition of its own, so that scans reused from one
// call to the next never mix: each answer names its own token.
func Test_Validate_retryParserFaultsConcurrent(t *testing.T) {
	const callers = 8

	var wg sync.WaitGroup

	got := make([]string, callers)

	for i := range callers {
		wg.Go(func() {
			token := "-" + strconv.Itoa(i+1)
			definition := retrierAt(`{"ErrorEquals":["States.ALL"],"MaxAttempts":` + token + `}`)

			for range 200 {
				diags := asl.Validate(definition, asl.Options{})
				if want := "ASLParserException " + parserFault(definition, token); asl.InvalidDefinitionMessage(diags) != want {
					got[i] = asl.InvalidDefinitionMessage(diags)

					return
				}
			}
		})
	}

	wg.Wait()

	for i, g := range got {
		require.Empty(t, g, "caller %d", i)
	}
}

// Test_Validate_retryParserFaultsEscapedName reads a member name spelled with
// an escape as the name it decodes to, as the rest of the validator does.
func Test_Validate_retryParserFaultsEscapedName(t *testing.T) {
	definition := pass(`{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","End":true,` +
		`"Retry":[{"ErrorEquals":["States.ALL"],"MaxAttempts":-1}]}`)

	diags := asl.Validate(definition, asl.Options{})
	require.Len(t, diags, 1, "%v", diags)
	require.Equal(t, "ASLParserException "+parserFault(definition, "-1"), asl.InvalidDefinitionMessage(diags))
}

// Test_Validate_retryParserFaultColumn counts the column in characters, as
// LocalStack's parser does, so a character of several bytes before the token
// counts once.
func Test_Validate_retryParserFaultColumn(t *testing.T) {
	definition := "{\"StartAt\":\"Sé\",\"States\":{\n" +
		"\"Sé\":{\"Type\":\"Task\",\"Comment\":\"🚀\",\"Resource\":\"arn:aws:states:::lambda:invoke\",\"End\":true," +
		"\"Retry\":[{\"MaxAttempts\":-1}]}}}"

	diags := asl.Validate(definition, asl.Options{})
	require.Len(t, diags, 1, "%v", diags)
	require.Equal(t, "ASLParserException line 2:113, at -1, mismatched input '-1' expecting INT",
		asl.InvalidDefinitionMessage(diags))
}
