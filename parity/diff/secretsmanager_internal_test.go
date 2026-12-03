package main

import (
	"regexp"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/kylecannon/gostack/internal/service"
	gostacksecrets "github.com/kylecannon/gostack/internal/service/secretsmanager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ = serveGostack(serviceSecrets, func() gostackServices {
	return gostackServices{regs: []service.Registration{gostacksecrets.New(func(string) {}).Registration()}}
})

// Test_secretsMessage checks that a secret ARN has only its random suffix
// replaced, and that a name ending in six characters is left whole when no
// suffix follows it.
func Test_secretsMessage(t *testing.T) {
	const prefix = "arn:aws:secretsmanager:us-east-1:000000000000:secret:"

	assert.Equal(t, prefix+"sm-a-1-"+normalized, secretsMessage(nil, prefix+"sm-a-1-AbCdEf"))
	assert.Equal(t, "Secret "+prefix+"sm-a-1-"+normalized+" not found",
		secretsMessage(nil, "Secret "+prefix+"sm-a-1-AbCdEf not found"))
	assert.Equal(t, prefix+"sm-a-1", secretsMessage(nil, prefix+"sm-a-1"))
	assert.Equal(t, prefix+"sm-a-1-AbCdEfG", secretsMessage(nil, prefix+"sm-a-1-AbCdEfG"))
	assert.Equal(t, "<12 chars>", charCount("abcdefghijkl"))
}

// Test_secretDeletionFact checks that the delete case records that a seven
// day recovery window puts the DeletionDate about seven days after the call,
// and that a date outside a day of slack is told apart.
func Test_secretDeletionFact(t *testing.T) {
	sd := newSide("a", newServer(t, nil))
	c := services[serviceSecrets].build(corpusOptions{}).filter(regexp.MustCompile("^secretsmanager/secret/delete$"))
	require.Len(t, c.cases, 1)

	facts := factsOf(newSession(sd, serviceSecrets).run(t.Context(), c.cases[0]))
	assert.Equal(t, map[string]any{
		"DeleteSecret RecoveryWindowInDays=7 deletes about 7 days after the call": "about 7 days",
	}, facts)

	at := time.Now()
	in := func(d time.Duration) *secretsmanager.DeleteSecretOutput {
		return &secretsmanager.DeleteSecretOutput{DeletionDate: aws.Time(at.Add(d))}
	}

	assert.Equal(t, "about 7 days", secretDeletionIn(in(7*day-time.Hour), at))
	assert.Equal(t, "720h0m0s after the call", secretDeletionIn(in(30*day), at))
	assert.Equal(t, "no DeletionDate", secretDeletionIn(nil, at))
}
