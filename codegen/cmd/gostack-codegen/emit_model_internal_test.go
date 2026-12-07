package main

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/codegen/spec"
	"github.com/kylecannon/gostack/internal/protocol/model"
	"github.com/stretchr/testify/require"
)

// Test_modelFile writes the model a client reads: the protocol botocore picks
// among those declared, the members in the spec's order with their traits,
// each exception's code, idempotency tokens and the request checksum trait; and the Model constant reads back to it.
func Test_modelFile(t *testing.T) {
	t.Parallel()

	const doc = `{"metadata":{"protocol":"query","protocols":["query","json"],"apiVersion":"2020-01-01",
		"endpointPrefix":"box","targetPrefix":"Box","jsonVersion":"1.0","serviceId":"Box Service",
		"awsQueryCompatible":{}},
		"operations":{"Put":{"name":"Put","http":{"method":"POST","requestUri":"/"},
			"input":{"shape":"PutIn"},"output":{"shape":"PutOut","resultWrapper":"PutResult"},
			"httpChecksum":{"requestAlgorithmMember":"Algo","requestChecksumRequired":true}}},
		"shapes":{"S":{"type":"string"},"T":{"type":"timestamp","timestampFormat":"iso8601"},
			"PutIn":{"type":"structure","members":{"Zeta":{"shape":"S"},
				"Alpha":{"shape":"T","locationName":"a"},"Token":{"shape":"S","idempotencyToken":true}}},
			"PutOut":{"type":"structure","members":{"Id":{"shape":"S"}}},
			"Gone":{"type":"structure","members":{},"exception":true,
				"error":{"code":"Box.Gone","httpStatusCode":404,"senderFault":true}}}}`

	svc, err := spec.ParseBytes([]byte(doc))
	require.NoError(t, err)

	g, err := newModel("box", serviceOptions{}, svc, nil)
	require.NoError(t, err)

	body, err := g.modelFile(svc)
	require.NoError(t, err)

	_, lit, ok := strings.Cut(body, "const Model = ")
	require.True(t, ok, body)

	raw := strings.TrimSpace(lit)
	if strings.HasPrefix(raw, "`") {
		raw = strings.Trim(raw, "`")
	} else {
		raw, err = strconv.Unquote(raw)
		require.NoError(t, err)
	}

	m, err := model.Parse(raw)
	require.NoError(t, err)

	require.Equal(t, model.Metadata{
		APIVersion: "2020-01-01", Protocol: "json", TargetPrefix: "Box", JSONVersion: "1.0", EndpointPrefix: "box",
		ServiceID: "Box Service", QueryCompatible: true,
	}, m.Metadata)

	op := m.Operations["Put"]
	require.Equal(t, "PutResult", op.Output.ResultWrapper)

	in := m.Shape(op.Input)
	require.Equal(t, []string{"Zeta", "Alpha"}, []string{in.Members[0].Name, in.Members[1].Name})
	require.Equal(t, "a", in.Lookup("Alpha").LocationName)
	require.Equal(t, "iso8601", m.Shape(in.Lookup("Alpha")).TimestampFormat)
	require.True(t, in.Lookup("Token").IdempotencyToken)
	require.Equal(t, "Algo", op.ChecksumMember)
	require.True(t, op.ChecksumRequired)

	gone := m.Shapes["Gone"]
	require.True(t, gone.Exception)
	require.Equal(t, "Box.Gone", gone.ErrorCode)

	// Nothing a client does not read is written.
	_, err = json.Marshal(m)
	require.NoError(t, err)
	require.NotContains(t, body, "httpStatusCode")
}
