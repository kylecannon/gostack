package awserr_test

import (
	"net/http"
	"testing"

	"github.com/kylecannon/gostack/internal/awserr"
)

// BenchmarkRead reads an error answer of each protocol family back: a json
// body with a namespaced __type, a query ErrorResponse, and S3's root Error.
func BenchmarkRead(b *testing.B) {
	cases := []struct{ name, body string }{
		{"proto=json", `{"__type":"com.amazonaws.dynamodb.v20120810#ResourceNotFoundException","message":"not found"}`},
		{"proto=query", `<ErrorResponse><Error><Type>Sender</Type><Code>NotFound</Code>` +
			`<Message>Topic does not exist</Message></Error><RequestId>r</RequestId></ErrorResponse>`},
		{"proto=rest-xml", `<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`},
	}

	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			raw := []byte(c.body)
			header := http.Header{}

			b.SetBytes(int64(len(raw)))
			b.ReportAllocs()

			for b.Loop() {
				_ = awserr.Read(http.StatusNotFound, header, raw)
			}
		})
	}
}
