package sdk_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/sdk"
	"github.com/stretchr/testify/require"
)

// The aws-sdk request and answer matrix (docs/standards.md, "Benchmarks"): one
// operation is a task's parameters normalised and written as the request of
// the service's wire protocol, or an answer read and renamed as Step
// Functions names its members. The protocol axis is json (DynamoDB PutItem),
// query (SNS Publish) and rest-xml (S3 PutObject and ListObjectsV2); the
// payload axis is the size of the string member each carries, small and
// 64 KiB.
var payloads = []struct {
	name string
	size int
}{{"small", 16}, {"64KiB", 64 << 10}}

var requests = []struct {
	service, op, params string
}{
	{nameDynamoDB, "putItem", `{"TableName":"t","Item":{"id":{"S":"1"},"pad":{"S":"%s"}}}`},
	{nameSNS, "publish", `{"TopicArn":"arn","Message":"%s","MessageAttributes":{"k":{"DataType":"String",` +
		`"StringValue":"v"}}}`},
	{"s3", "putObject", `{"Bucket":"b","Key":"k","Body":"%s","ContentType":"text/plain"}`},
}

// BenchmarkRequest normalises a task's parameters and writes the request.
func BenchmarkRequest(b *testing.B) {
	for _, r := range requests {
		for _, p := range payloads {
			b.Run(fmt.Sprintf("service=%s/payload=%s", r.service, p.name), func(b *testing.B) {
				svc := sdk.Lookup(r.service)
				op := svc.Operation(r.op)
				params, err := asl.ParseJSON(fmt.Sprintf(r.params, strings.Repeat("x", p.size)))
				require.NoError(b, err)

				b.SetBytes(int64(p.size))
				b.ReportAllocs()

				for b.Loop() {
					_, err := svc.Request(op, svc.Normalize(op, params), account, region)
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkResponse reads an answer and renames its members.
func BenchmarkResponse(b *testing.B) {
	answers := []struct {
		service, op string
		body        func(pad string) string
	}{
		{nameDynamoDB, "getItem", func(pad string) string { return `{"Item":{"id":{"S":"1"},"pad":{"S":"` + pad + `"}}}` }},
		{nameSNS, "publish", func(pad string) string {
			return `<PublishResponse><PublishResult><MessageId>` + pad + `</MessageId></PublishResult></PublishResponse>`
		}},
		{"s3", "listObjectsV2", func(pad string) string {
			return `<ListBucketResult><Name>b</Name><Contents><Key>` + pad + `</Key><Size>3</Size></Contents>` +
				`</ListBucketResult>`
		}},
		{"s3", "getObject", func(pad string) string { return pad }},
	}

	for _, a := range answers {
		for _, p := range payloads {
			b.Run(fmt.Sprintf("service=%s/op=%s/payload=%s", a.service, a.op, p.name), func(b *testing.B) {
				svc := sdk.Lookup(a.service)
				op := svc.Operation(a.op)
				resp := inproc.Response{
					Status: http.StatusOK, Header: http.Header{}, Body: []byte(a.body(strings.Repeat("x", p.size))),
				}

				b.SetBytes(int64(p.size))
				b.ReportAllocs()

				for b.Loop() {
					out, err := svc.Response(op, resp)
					if err != nil {
						b.Fatal(err)
					}

					_ = svc.Cased(op, out)
				}
			})
		}
	}
}
