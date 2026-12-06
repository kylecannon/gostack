package asl_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
	"github.com/stretchr/testify/require"
)

// Test_Validate_retryLimits holds a retrier's fields to the bounds LocalStack
// builds them with, and to the ValueError text it raises outside them. An
// IntervalSeconds of 0 would let a retry loop run without ever waiting.
func Test_Validate_retryLimits(t *testing.T) {
	for name, tc := range map[string]struct {
		giveRetrier string
		wantArgs    string
	}{
		"interval zero": {
			`"IntervalSeconds":0`,
			`["IntervalSeconds value MUST be a positive integer between 1 and 99999999, got '0'."]`,
		},
		"interval too long": {
			`"IntervalSeconds":100000000`,
			`["IntervalSeconds value MUST be a positive integer between 1 and 99999999, got '100000000'."]`,
		},
		"attempts too many": {
			`"MaxAttempts":100000000`,
			`["MaxAttempts value MUST be a positive integer between 0 and 99999999, got '100000000'."]`,
		},
		"max delay zero": {
			`"MaxDelaySeconds":0`,
			`["MaxDelaySeconds value MUST be a positive integer between 1 and 31622401, got '0'."]`,
		},
		"backoff zero": {
			`"BackoffRate":0`,
			`["The value of BackoffRate MUST be greater than or equal to 1.0, got '0.0'."]`,
		},
		"backoff under one": {
			`"BackoffRate":0.5`,
			`["The value of BackoffRate MUST be greater than or equal to 1.0, got '0.5'."]`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			definition := pass(`{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","End":true,
				"Retry":[{"ErrorEquals":["States.ALL"],` + tc.giveRetrier + `}]}`)
			diags := asl.Validate(definition, asl.Options{})
			require.Len(t, diags, 1, "%v", diags)
			require.Equal(t, "Error=ValueError Args="+tc.wantArgs+" in definition '"+definition+"'.",
				asl.InvalidDefinitionMessage(diags))
		})
	}

	accepted := pass(`{"Type":"Task","Resource":"arn:aws:states:::lambda:invoke","End":true,"Retry":[{
		"ErrorEquals":["States.ALL"],"IntervalSeconds":1,"MaxAttempts":0,"MaxDelaySeconds":31622401,"BackoffRate":1}]}`)
	require.Empty(t, asl.Validate(accepted, asl.Options{}))
}

// Test_Validate_negativeMaxAttempts: a MaxAttempts below zero never reaches
// LocalStack's retrier, whose parser takes an INT, and is answered with the
// parser's error and the place it stopped.
func Test_Validate_negativeMaxAttempts(t *testing.T) {
	head := "{\n  \"StartAt\":\"S\",\"States\":{\"S\":{\"Type\":\"Task\"," +
		"\"Resource\":\"arn:aws:states:::lambda:invoke\",\"End\":true,\"Retry\":[{\"ErrorEquals\":[\"States.ALL\"]," +
		"\"MaxAttempts\":"
	definition := head + "-1}]}}}"
	column := len(head) - strings.Index(head, "\n") - 1

	diags := asl.Validate(definition, asl.Options{})
	require.Len(t, diags, 1, "%v", diags)
	require.Equal(t, "ASLParserException line 2:"+strconv.Itoa(column)+", at -1, mismatched input '-1' expecting INT",
		asl.InvalidDefinitionMessage(diags))
}
