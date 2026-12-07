package sdk_test

import (
	"net/http"
	"testing"

	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/sdk"
	"github.com/stretchr/testify/require"
)

// The tests below hold the calls to what botocore does as a client before it
// sends a request, and to the model it reads unpatched.

func TestRequestFillsIdempotencyToken(t *testing.T) {
	t.Parallel()

	sm := sdk.Lookup("secretsmanager")
	create := sm.Operation("createSecret")

	call, err := sm.Request(create, parse(t, `{"Name":"s","SecretString":"v"}`), account, region)
	require.NoError(t, err)

	body, err := asl.ParseJSON(string(call.Body))
	require.NoError(t, err)

	token, ok := body.(*asl.Object).Get("ClientRequestToken") //nolint:forcetypeassert // a request is an object
	require.True(t, ok, "botocore fills an idempotency token the parameters lack")
	require.Len(t, token, 36)

	call, err = sm.Request(create, parse(t, `{"Name":"s","ClientRequestToken":"mine"}`), account, region)
	require.NoError(t, err)
	require.Contains(t, string(call.Body), `"ClientRequestToken":"mine"`, "a given token is kept")
}

// botocore runs without parameter validation in LocalStack's Step Functions,
// so a null fails only where its JSON serializer walks it.
func TestRequestNulls(t *testing.T) {
	t.Parallel()

	ddb := sdk.Lookup(nameDynamoDB)
	put := ddb.Operation("putItem")

	_, err := ddb.Request(put, parse(t, `{"TableName":"t","Key":null,"Item":null}`), account, region)
	require.EqualError(t, err, "'Key'", "a member the input lacks is a KeyError, null or not")

	_, err = ddb.Request(put, parse(t, `{"TableName":"t","Item":null}`), account, region)
	require.EqualError(t, err, "'NoneType' object has no attribute 'items'")

	scan := ddb.Operation("scan")

	_, err = ddb.Request(scan, parse(t, `{"TableName":"t","AttributesToGet":null}`), account, region)
	require.EqualError(t, err, "'NoneType' object is not iterable")

	call, err := ddb.Request(put, parse(t, `{"TableName":"t","Item":{"k":{"S":"v"}},"ReturnValues":null}`),
		account, region)
	require.NoError(t, err)
	require.JSONEq(t, `{"TableName":"t","Item":{"k":{"S":"v"}}}`, string(call.Body), "a null scalar is left out")
}

func TestRequestChecksum(t *testing.T) {
	t.Parallel()

	s3 := sdk.Lookup("s3")
	put := s3.Operation("putObject")

	call, err := s3.Request(put, parse(t, `{"Bucket":"b","Key":"k","Body":"text data"}`), account, region)
	require.NoError(t, err)
	// base64 of the big-endian CRC32 of "text data".
	require.Equal(t, "0Q/6SA==", call.Header.Get("X-Amz-Checksum-Crc32"))
	require.Equal(t, "CRC32", call.Header.Get("X-Amz-Sdk-Checksum-Algorithm"))

	call, err = s3.Request(put, parse(t, `{"Bucket":"b","Key":"k","Body":"x","ChecksumSHA256":"c"}`),
		account, region)
	require.NoError(t, err)
	require.Empty(t, call.Header.Get("X-Amz-Checksum-Crc32"), "a checksum the parameters give is the one sent")

	get := s3.Operation("getObject")

	call, err = s3.Request(get, parse(t, `{"Bucket":"b","Key":"k"}`), account, region)
	require.NoError(t, err)
	require.Empty(t, call.Header.Get("X-Amz-Checksum-Crc32"), "an operation without the trait sends none")
}

func TestResponseUnpatchedModel(t *testing.T) {
	t.Parallel()

	s3 := sdk.Lookup("s3")
	get := s3.Operation("getObject")

	out, err := s3.Response(get, inproc.Response{Status: http.StatusOK, Body: []byte("x")})
	require.NoError(t, err)

	_, ok := s3.Cased(get, out).(*asl.Object).Get("StatusCode") //nolint:forcetypeassert // an answer is an object
	require.False(t, ok, "StatusCode is a member only LocalStack's patches add")
}
