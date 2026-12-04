package asl_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
	"github.com/stretchr/testify/require"
)

// mapWithLabel is a distributed Map state machine whose Map state has label.
func mapWithLabel(t *testing.T, label string) string {
	t.Helper()

	encoded, err := json.Marshal(label)
	require.NoError(t, err)

	return `{"StartAt": "M", "States": {"M": {"Type": "Map", "ItemProcessor": {"StartAt": "I", ` +
		`"States": {"I": {"Type": "Pass", "End": true}}}, "Label": ` + string(encoded) + `, "End": true}}}`
}

// Test_Validate_label holds the Map Label checks to the ValueError text of
// LocalStack's test_sfn_api_map_run snapshots: the argument as Python prints a
// list of one string, then the definition as sent.
func Test_Validate_label(t *testing.T) {
	for name, tc := range map[string]struct {
		label string
		args  string
	}{
		"empty":       {"", `['Label cannot be empty']`},
		"too long":    {"12345678901234567890123456789012345678901", `['Label cannot exceed 40 characters']`},
		"space":       {"label_ ", `["Label contains invalid character: ' '"]`},
		"backslash":   {`label_\`, `["Label contains invalid character: '\\\\'"]`},
		"double":      {`label_"`, `['Label contains invalid character: \'"\'']`},
		"newline":     {"label_\n", `["Label contains invalid character: '\\n'"]`},
		"nul":         {"label_\x00", `["Label contains invalid character: '\\x00'"]`},
		"delete":      {"label_\x7f", `["Label contains invalid character: '\\x7f'"]`},
		"c1 control":  {"label_\u0080", `["Label contains invalid character: '\\x80'"]`},
		"first match": {"a b?c", `["Label contains invalid character: ' '"]`},
	} {
		t.Run(name, func(t *testing.T) {
			definition := mapWithLabel(t, tc.label)
			diags := asl.Validate(definition, asl.Options{})
			require.Len(t, diags, 1)
			require.Equal(t, asl.CodeSchema, diags[0].Code)
			require.Empty(t, diags[0].Location)
			require.Equal(t, "Error=ValueError Args="+tc.args+" in definition '"+definition+"'.",
				asl.InvalidDefinitionMessage(diags))
		})
	}
}

// Test_Validate_labelAccepted holds labels LocalStack accepts.
func Test_Validate_labelAccepted(t *testing.T) {
	for _, label := range []string{"a", "1234567890123456789012345678901234567890", "label-1_x.y", "é"} {
		require.Empty(t, asl.Validate(mapWithLabel(t, label), asl.Options{}), label)
	}
}

// Test_Validate_labelAfterSchema reports a schema fault, not the label, when
// a definition has both.
func Test_Validate_labelAfterSchema(t *testing.T) {
	definition := `{"StartAt": "M", "States": {"M": {"Type": "Map", "Label": "", "End": true}}}`

	diags := asl.Validate(definition, asl.Options{})
	require.Len(t, diags, 1)
	require.Equal(t, "SCHEMA_VALIDATION_FAILED: These fields are required: [ItemProcessor] at /States/M",
		diags[0].String())
}
