package sdk_test

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/sdk"
	"github.com/stretchr/testify/require"
)

const (
	account      = "000000000000"
	region       = "us-east-1"
	nameDynamoDB = "dynamodb"
	nameSNS      = "sns"
)

func parse(t *testing.T, text string) any {
	t.Helper()

	v, err := asl.ParseJSON(text)
	require.NoError(t, err)

	return v
}

func TestLookup(t *testing.T) {
	t.Parallel()

	for _, name := range []string{
		nameDynamoDB, "dynamodbstreams", "iam", "kms", "lambda", "logs", "s3", "secretsmanager", "ses", nameSNS, "sqs",
		"ssm", "stepfunctions", "sts",
	} {
		s := sdk.Lookup(name)
		require.NotNil(t, s, name)
		require.NotEmpty(t, s.Operations, name)
	}

	require.Nil(t, sdk.Lookup("ec2"))
	require.Equal(t, "stepfunctions", sdk.BotoName("sfn"))
	require.Equal(t, "stepfunctions", sdk.BotoName("states"))
	require.Equal(t, "sqs", sdk.BotoName("sqs"))

	s3 := sdk.Lookup("s3")
	require.Equal(t, "ListObjectsV2", s3.Operation("listObjectsV2").Name)
	require.Equal(t, "GetObject", s3.Operation("GetObject").Name)
	require.Nil(t, s3.Operation("getObjects"))
	require.Equal(t, "NoSuchKey", s3.Exception("NoSuchKey"))
	require.Empty(t, s3.Exception("Bogus"))

	// A query-compatible service's exception is found by its json code.
	require.Equal(t, "QueueDoesNotExist", sdk.Lookup("sqs").Exception("QueueDoesNotExist"))
}

func TestNormalize(t *testing.T) {
	t.Parallel()

	ddb := sdk.Lookup(nameDynamoDB)
	op := ddb.Operation("putItem")

	params := parse(t, `{"item":{"id":{"S":"1"},"n":{"N":2}},"Bogus":1,"tableName":{"a":1}}`)
	got := ddb.Normalize(op, params)

	// Keys that name a member move after the others under its name; a
	// string member that is not a string becomes its JSON. Inside the map of
	// items nothing changes.
	keys := got.(*asl.Object).Keys() //nolint:forcetypeassert // an object
	require.Equal(t, []string{"Bogus", "Item", "TableName"}, keys)
	require.JSONEq(t, `{"Bogus": 1, "Item": {"id": {"S": "1"}, "n": {"N": 2}}, "TableName": "{\"a\": 1}"}`,
		asl.Spaced(got))
	require.JSONEq(t, `{"item": {"id": {"S": "1"}, "n": {"N": 2}}, "Bogus": 1, "tableName": {"a": 1}}`,
		asl.Spaced(params), "the parameters are not changed")

	// A structure in a list is read too.
	sqs := sdk.Lookup("sqs")
	batch := sqs.Normalize(sqs.Operation("sendMessageBatch"),
		parse(t, `{"QueueUrl":"q","Entries":[{"id":"1","messageBody":{"a":1}}]}`))
	require.JSONEq(t, `{"QueueUrl": "q", "Entries": [{"Id": "1", "MessageBody": "{\"a\": 1}"}]}`, asl.Spaced(batch))
}

func TestRequestJSON(t *testing.T) {
	t.Parallel()

	ddb := sdk.Lookup(nameDynamoDB)
	op := ddb.Operation("putItem")

	call, err := ddb.Request(op, ddb.Normalize(op, parse(t, `{"TableName":"t","Item":{"id":{"S":"1"}}}`)),
		account, region)
	require.NoError(t, err)
	require.Equal(t, "DynamoDB_20120810.PutItem", call.Target)
	require.Equal(t, "application/x-amz-json-1.0", call.ContentType)
	require.Equal(t, nameDynamoDB, call.Service)
	require.Equal(t, account, call.Account)
	require.JSONEq(t, `{"TableName":"t","Item":{"id":{"S":"1"}}}`, string(call.Body))

	// A blob goes in base64; a parameter the input lacks is botocore's KeyError.
	kms := sdk.Lookup("kms")
	enc := kms.Operation("encrypt")

	call, err = kms.Request(enc, kms.Normalize(enc, parse(t, `{"KeyId":"k","Plaintext":"hi"}`)), account, region)
	require.NoError(t, err)
	require.JSONEq(t, `{"KeyId":"k","Plaintext":"ImhpIg=="}`, string(call.Body), "the blob is the JSON of the string")

	_, err = kms.Request(enc, parse(t, `{"Nope":1}`), account, region)
	require.EqualError(t, err, "'Nope'")
}

func TestRequestQuery(t *testing.T) {
	t.Parallel()

	sns := sdk.Lookup(nameSNS)
	op := sns.Operation("publish")

	call, err := sns.Request(op, sns.Normalize(op, parse(t, `{"TopicArn":"arn","Message":{"a":1},
		"MessageAttributes":{"k":{"DataType":"String","StringValue":"v"}}}`)), account, region)
	require.NoError(t, err)
	require.Equal(t, http.MethodPost, call.Method)
	require.Equal(t, nameSNS, call.Service)

	form, err := url.ParseQuery(string(call.Body))
	require.NoError(t, err)
	require.Equal(t, url.Values{
		"Action": {"Publish"}, "Version": {"2010-03-31"}, "TopicArn": {"arn"}, "Message": {`{"a": 1}`},
		"MessageAttributes.entry.1.Name":              {"k"},
		"MessageAttributes.entry.1.Value.DataType":    {"String"},
		"MessageAttributes.entry.1.Value.StringValue": {"v"},
	}, form)
}

func TestRequestRestXML(t *testing.T) {
	t.Parallel()

	s3 := sdk.Lookup("s3")
	put := s3.Operation("putObject")

	call, err := s3.Request(put, s3.Normalize(put,
		parse(t, `{"Bucket":"b","Key":"a/b c","Body":"text data","ContentType":"text/plain"}`)), account, region)
	require.NoError(t, err)
	require.Equal(t, http.MethodPut, call.Method)
	require.Equal(t, "/b/a/b c", call.Path)
	require.Equal(t, `"text data"`, string(call.Body), "a body that is not bytes is sent as its JSON")
	require.Equal(t, "text/plain", call.Header.Get("Content-Type"))

	list := s3.Operation("listObjectsV2")

	call, err = s3.Request(list, parse(t, `{"Bucket":"b","Prefix":"p/","MaxKeys":2}`), account, region)
	require.NoError(t, err)
	require.Equal(t, http.MethodGet, call.Method)
	require.Equal(t, "/b", call.Path)
	require.Equal(t, url.Values{"list-type": {"2"}, "prefix": {"p/"}, "max-keys": {"2"}}, call.Query)

	tagging := s3.Operation("putBucketTagging")

	call, err = s3.Request(tagging, parse(t, `{"Bucket":"b","Tagging":{"TagSet":[{"Key":"k","Value":"v"}]}}`),
		account, region)
	require.NoError(t, err)
	require.Equal(t, url.Values{"tagging": {""}}, call.Query)
	require.Equal(t, `<Tagging xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><TagSet><Tag><Key>k</Key>`+
		`<Value>v</Value></Tag></TagSet></Tagging>`, string(call.Body))
}

func TestResponseJSON(t *testing.T) {
	t.Parallel()

	sfn := sdk.Lookup("stepfunctions")
	op := sfn.Operation("startExecution")

	out, err := sfn.Response(op, inproc.Response{
		Status: http.StatusOK, Body: []byte(`{"executionArn":"arn","startDate":1.7e9,"extra":1}`),
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"executionArn": "arn", "startDate": "2023-11-14T22:13:20+00:00"}`, asl.Spaced(out))
	require.JSONEq(t, `{"ExecutionArn": "arn", "StartDate": "2023-11-14T22:13:20+00:00"}`,
		asl.Spaced(sfn.Cased(op, out)))

	ddb := sdk.Lookup(nameDynamoDB)
	get := ddb.Operation("getItem")

	out, err = ddb.Response(get, inproc.Response{
		Status: http.StatusOK, Body: []byte(`{"Item":{"b":{"B":"AAH/"},"s":{"S":"x"}}}`),
	})
	require.NoError(t, err)
	// A blob is Python's repr of its bytes, and a map's keys keep their case.
	require.JSONEq(t, `{"Item": {"b": {"B": "b'\\x00\\x01\\xff'"}, "s": {"S": "x"}}}`, asl.Spaced(ddb.Cased(get, out)))
}

func TestResponseQuery(t *testing.T) {
	t.Parallel()

	sns := sdk.Lookup(nameSNS)
	op := sns.Operation("publish")

	out, err := sns.Response(op, inproc.Response{Status: http.StatusOK, Body: []byte(
		`<PublishResponse xmlns="http://sns.amazonaws.com/doc/2010-03-31/"><PublishResult>` +
			`<MessageId>m-1</MessageId></PublishResult><ResponseMetadata><RequestId>r</RequestId>` +
			`</ResponseMetadata></PublishResponse>`)})
	require.NoError(t, err)
	require.JSONEq(t, `{"MessageId": "m-1"}`, asl.Spaced(sns.Cased(op, out)))
}

func TestResponseRestXML(t *testing.T) {
	t.Parallel()

	s3 := sdk.Lookup("s3")
	get := s3.Operation("getObject")

	header := http.Header{}
	header.Set("Content-Length", "9")
	header.Set("Content-Type", "text/plain")
	header.Set("ETag", `"e"`)
	header.Set("Last-Modified", "Tue, 14 Nov 2023 22:13:20 GMT")
	header.Set("X-Amz-Meta-Owner", "ada")

	out, err := s3.Response(get, inproc.Response{Status: http.StatusOK, Header: header, Body: []byte("text data")})
	require.NoError(t, err)

	cased := s3.Cased(get, out).(*asl.Object) //nolint:forcetypeassert // an answer is an object
	for k, want := range map[string]any{
		"Body": "text data", "ContentLength": int64(9), "ContentType": "text/plain", "ETag": `"e"`,
		"LastModified": "2023-11-14T22:13:20+00:00",
	} {
		v, ok := cased.Get(k)
		require.True(t, ok, k)
		require.Equal(t, want, v, k)
	}

	meta, _ := cased.Get("Metadata")
	require.JSONEq(t, `{"owner": "ada"}`, asl.Spaced(meta))

	list := s3.Operation("listObjectsV2")

	out, err = s3.Response(list, inproc.Response{Status: http.StatusOK, Body: []byte(
		`<ListBucketResult><Name>b</Name><KeyCount>1</KeyCount><IsTruncated>false</IsTruncated>` +
			`<Contents><Key>k</Key><Size>3</Size></Contents></ListBucketResult>`)})
	require.NoError(t, err)
	require.JSONEq(t, `{"IsTruncated": false, "Name": "b", "KeyCount": 1, "Contents": [{"Key": "k", "Size": 3}]}`,
		asl.Spaced(s3.Cased(list, out)))
}
