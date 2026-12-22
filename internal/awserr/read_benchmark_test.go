package awserr_test

import (
	"net/http"
	"testing"

	"github.com/kylecannon/gostack/internal/awserr"
)

// BenchmarkRead reads an error answer of each protocol family back: a json
// body with a namespaced __type, a query ErrorResponse, and S3's root Error;
// then the code from the X-Amzn-Errortype header of a rest-json answer, and
// an answer to HEAD, whose empty body leaves the code to the status.
func BenchmarkRead(b *testing.B) {
	cases := []struct {
		name, body string
		header     http.Header
	}{
		{name: "proto=json", body: `{"__type":"com.amazonaws.dynamodb.v20120810#ResourceNotFoundException",` +
			`"message":"not found"}`},
		{name: "proto=query", body: `<ErrorResponse><Error><Type>Sender</Type><Code>NotFound</Code>` +
			`<Message>Topic does not exist</Message></Error><RequestId>r</RequestId></ErrorResponse>`},
		{name: "proto=rest-xml", body: `<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.` +
			`</Message></Error>`},
		{
			name:   "proto=rest-json/code=header",
			body:   `{"message":"Function not found"}`,
			header: http.Header{errorTypeHeader: {"ResourceNotFoundException:http://internal.amazon.com/"}},
		},
		{name: "proto=rest-xml/body=none"},
	}

	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			raw := []byte(c.body)

			header := c.header
			if header == nil {
				header = http.Header{}
			}

			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()

			for b.Loop() {
				_ = awserr.Read(http.StatusNotFound, header, raw)
			}
		})
	}
}
