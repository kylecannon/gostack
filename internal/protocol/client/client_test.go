package client_test

import (
	"net/http"
	"testing"

	"github.com/kylecannon/gostack/internal/inproc"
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

func params(t testing.TB, text string) *pyjson.Object {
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

// An answer that is an event stream is refused before the call runs, and
// when it is read anyway, instead of parsing its frames as JSON.
func TestEventStreamRefused(t *testing.T) {
	t.Parallel()

	lambda := client.Lookup("lambda")
	stream := lambda.Operations["InvokeWithResponseStream"]
	in := params(t, `{"FunctionName":"f","Payload":"{}"}`)

	_, err := lambda.Request(stream, in, account, region)
	require.ErrorIs(t, err, client.ErrEventStream)
	require.ErrorContains(t, err, "InvokeWithResponseStream of lambda")

	_, err = lambda.Response(stream, inproc.Response{
		Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/vnd.amazon.eventstream"}},
		Body: []byte{0, 0, 0, 16, 0, 0, 0, 0, 5, 194, 72, 235, 125, 152, 200, 255},
	})
	require.ErrorIs(t, err, client.ErrEventStream)

	_, err = lambda.Request(lambda.Operations["Invoke"], in, account, region)
	require.NoError(t, err, "a plain invoke is no event stream")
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

	kms := client.Lookup("kms")

	_, err = kms.Request(kms.Operations["Encrypt"], params(t, `{"KeyId":"k","Plaintext":null}`), account, region)
	require.EqualError(t, err, "a bytes-like object is required, not 'NoneType'", "base64 of a null blob")

	_, err = ddb.Request(ddb.Operations["ListBackups"], params(t, `{"TimeRangeLowerBound":null}`), account, region)
	require.EqualError(t, err, `Invalid timestamp "None": Parser must be a string or character stream, not NoneType`)

	sns := client.Lookup("sns")
	publish := sns.Operations["Publish"]

	_, err = sns.Request(publish, params(t, `{"Message":"m","Nope":null}`), account, region)
	require.EqualError(t, err, "'Nope'", "the query serializer finds the member first too")

	call, err = sns.Request(publish, params(t, `{"Message":"m","Subject":null}`), account, region)
	require.NoError(t, err)
	require.NotContains(t, string(call.Body), "Subject", "a null scalar is left out")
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

	// botocore 1.42.59 sends the named algorithm's sum, as given in case.
	call, err = s3.Request(put, params(t, `{"Bucket":"b","Key":"k","Body":"text data","ChecksumAlgorithm":"sha256"}`),
		account, region)
	require.NoError(t, err)
	require.Equal(t, "qjPZ8c8f+JrnFxeNHWhW2zKLjuFAcJt6uxx2P+52DD0=", call.Header.Get("X-Amz-Checksum-Sha256"))
	require.Equal(t, "sha256", call.Header.Get("X-Amz-Sdk-Checksum-Algorithm"))
	require.Empty(t, call.Header.Get("X-Amz-Checksum-Crc32"))

	_, err = s3.Request(put, params(t, `{"Bucket":"b","Key":"k","Body":"x","ChecksumAlgorithm":"MD5"}`),
		account, region)
	require.EqualError(t, err, "Unsupported checksum algorithm: md5")

	get := s3.Operations["GetObject"]

	call, err = s3.Request(get, params(t, `{"Bucket":"b","Key":"k"}`), account, region)
	require.NoError(t, err)
	require.Empty(t, call.Header.Get("X-Amz-Checksum-Crc32"), "an operation without the trait sends none")
}
