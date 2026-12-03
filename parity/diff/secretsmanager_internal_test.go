package main

import (
	"testing"

	"github.com/kylecannon/gostack/internal/service"
	gostacksecrets "github.com/kylecannon/gostack/internal/service/secretsmanager"
	"github.com/stretchr/testify/assert"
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
