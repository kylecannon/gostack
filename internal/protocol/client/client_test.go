package client_test

import (
	"testing"

	"github.com/kylecannon/gostack/internal/protocol/client"
	"github.com/kylecannon/gostack/internal/pyjson"
	"github.com/stretchr/testify/require"
)

// The tests below hold the calls to what botocore does as a client before it
// sends a request, and to the model it reads unpatched.

const (
	account = "000000000000"
	region  = "us-east-1"
)

func params(t *testing.T, text string) *pyjson.Object {
	t.Helper()

	v, err := pyjson.Parse(text)
	require.NoError(t, err)

	o, ok := v.(*pyjson.Object)
	require.True(t, ok, "parameters are an object")

	return o
}

func TestLookup(t *testing.T) {
	t.Parallel()

	s3 := client.Lookup("s3")
	require.NotNil(t, s3)
	require.Equal(t, "s3", s3.Name())
	require.Nil(t, client.Lookup("ec2"))
	require.Equal(t, "QueueDoesNotExist", client.Lookup("sqs").Exception("QueueDoesNotExist"))
	require.Empty(t, client.Lookup("sqs").Exception("NoSuchThing"))
}

func TestRequestFillsIdempotencyToken(t *testing.T) {
	t.Parallel()

	sm := client.Lookup("secretsmanager")
	create := sm.Operations["CreateSecret"]

	call, err := sm.Request(create, params(t, `{"Name":"s","SecretString":"v"}`), account, region)
	require.NoError(t, err)

	body := params(t, string(call.Body))

	token, ok := body.Get("ClientRequestToken")
	require.True(t, ok, "botocore fills an idempotency token the parameters lack")
	require.Len(t, token, 36)

	call, err = sm.Request(create, params(t, `{"Name":"s","ClientRequestToken":"mine"}`), account, region)
	require.NoError(t, err)
	require.Contains(t, string(call.Body), `"ClientRequestToken":"mine"`, "a given token is kept")
}

// botocore runs without parameter validation in LocalStack's Step Functions,
// so a null fails only where its JSON serializer walks it.
func TestRequestNulls(t *testing.T) {
	t.Parallel()

	ddb := client.Lookup("dynamodb")
	put := ddb.Operations["PutItem"]

	_, err := ddb.Request(put, params(t, `{"TableName":"t","Key":null,"Item":null}`), account, region)
	require.EqualError(t, err, "'Key'", "a member the input lacks is a KeyError, null or not")

	_, err = ddb.Request(put, params(t, `{"TableName":"t","Item":null}`), account, region)
	require.EqualError(t, err, "'NoneType' object has no attribute 'items'")

	scan := ddb.Operations["Scan"]

	_, err = ddb.Request(scan, params(t, `{"TableName":"t","AttributesToGet":null}`), account, region)
	require.EqualError(t, err, "'NoneType' object is not iterable")

	call, err := ddb.Request(put, params(t, `{"TableName":"t","Item":{"k":{"S":"v"}},"ReturnValues":null}`),
		account, region)
	require.NoError(t, err)
	require.JSONEq(t, `{"TableName":"t","Item":{"k":{"S":"v"}}}`, string(call.Body), "a null scalar is left out")
}

func TestRequestChecksum(t *testing.T) {
	t.Parallel()

	s3 := client.Lookup("s3")
	put := s3.Operations["PutObject"]

	call, err := s3.Request(put, params(t, `{"Bucket":"b","Key":"k","Body":"text data"}`), account, region)
	require.NoError(t, err)
	// base64 of the big-endian CRC32 of "text data".
	require.Equal(t, "0Q/6SA==", call.Header.Get("X-Amz-Checksum-Crc32"))
	require.Equal(t, "CRC32", call.Header.Get("X-Amz-Sdk-Checksum-Algorithm"))

	call, err = s3.Request(put, params(t, `{"Bucket":"b","Key":"k","Body":"x","ChecksumSHA256":"c"}`),
		account, region)
	require.NoError(t, err)
	require.Empty(t, call.Header.Get("X-Amz-Checksum-Crc32"), "a checksum the parameters give is the one sent")

	get := s3.Operations["GetObject"]

	call, err = s3.Request(get, params(t, `{"Bucket":"b","Key":"k"}`), account, region)
	require.NoError(t, err)
	require.Empty(t, call.Header.Get("X-Amz-Checksum-Crc32"), "an operation without the trait sends none")
}
