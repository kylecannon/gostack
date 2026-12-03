package main

import (
	"testing"

	"github.com/kylecannon/gostack/internal/service"
	gostackssm "github.com/kylecannon/gostack/internal/service/ssm"
	"github.com/stretchr/testify/assert"
)

var _ = serveGostack(serviceSSM, func() gostackServices {
	return gostackServices{regs: []service.Registration{gostackssm.New().Registration()}}
})

// Test_ssmMessage checks that a maintenance window id is written as its
// label, any other as normalized, and that a secret ARN's suffix is replaced.
func Test_ssmMessage(t *testing.T) {
	l := labels{"mw-0123456789abcdef0": "<window@#1>"}

	assert.Equal(t, "Maintenance window <window@#1> does not exist",
		ssmMessage(l, "Maintenance window mw-0123456789abcdef0 does not exist"))
	assert.Equal(t, normalized, ssmMessage(l, "mw-0123456789abcdef1"))
	assert.Equal(t, "arn:aws:secretsmanager:us-east-1:000000000000:secret:s-1-"+normalized,
		ssmMessage(nil, "arn:aws:secretsmanager:us-east-1:000000000000:secret:s-1-AbCdEf"))
	assert.Equal(t, "/diff/list/path/p2", paramName("ssm/list/path", 2))
}

// Test_sourceResult checks that LocalStack's spaced text and gostack's
// compact one, with different creation times, compare equal, and that text
// that is not a JSON object is left as sent.
func Test_sourceResult(t *testing.T) {
	const arn = "arn:aws:secretsmanager:us-east-1:000000000000:secret:s-1-"

	gostack := `{"ARN":"` + arn + `AbCdEf","createdDate":1700000001,"name":"s-1"}`
	localstack := `{"name": "s-1", "createdDate": 1700000000.0, "ARN": "` + arn + `XyZwVu"}`

	want := `{"ARN":"` + arn + normalized + `","createdDate":"` + normalized + `","name":"s-1"}`
	assert.Equal(t, want, sourceResult(nil, gostack))
	assert.Equal(t, want, sourceResult(nil, localstack))
	assert.Equal(t, "not json", sourceResult(nil, "not json"))
}
