package client_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/protocol/client"
)

// The request branches botocore takes before it sends (docs/standards.md,
// "Benchmarks"): the sum of the checksum algorithm the parameters name, over
// a small and a 64 KiB body, and the failure of a null the serializer cannot
// write, in json and query.
var checksumBodies = []struct {
	name string
	size int
}{{"small", 16}, {"64KiB", 64 << 10}}

// BenchmarkRequestChecksum writes an S3 PutObject that names its checksum
// algorithm, so one operation hashes the body once.
func BenchmarkRequestChecksum(b *testing.B) {
	s3 := client.Lookup("s3")
	put := s3.Operations["PutObject"]

	for _, algorithm := range []string{"CRC32", "SHA256"} {
		for _, body := range checksumBodies {
			b.Run(fmt.Sprintf("algorithm=%s/payload=%s", algorithm, body.name), func(b *testing.B) {
				in := params(b, `{"Bucket":"b","Key":"k","ChecksumAlgorithm":"`+algorithm+`","Body":"`+
					strings.Repeat("x", body.size)+`"}`)

				b.SetBytes(int64(body.size))
				b.ReportAllocs()

				for b.Loop() {
					_, err := s3.Request(put, in, account, region)
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkRequestNull writes a request whose null botocore fails on: a json
// timestamp, and a query member the input lacks.
func BenchmarkRequestNull(b *testing.B) {
	cases := []struct {
		name, service, op, params string
	}{
		{"proto=json/null=timestamp", "dynamodb", "ListBackups", `{"TableName":"t","TimeRangeLowerBound":null}`},
		{"proto=query/null=unknown", "sns", "Publish", `{"Message":"m","Nope":null}`},
	}

	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			svc := client.Lookup(c.service)
			op := svc.Operations[c.op]
			in := params(b, c.params)

			b.ReportAllocs()

			for b.Loop() {
				_, err := svc.Request(op, in, account, region)
				if err == nil {
					b.Fatal("the request did not fail")
				}
			}
		})
	}
}
