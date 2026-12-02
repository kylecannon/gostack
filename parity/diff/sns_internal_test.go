package main

import (
	"bytes"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/kylecannon/gostack/internal/service"
	gostacksns "github.com/kylecannon/gostack/internal/service/sns"
	gostacksqs "github.com/kylecannon/gostack/internal/service/sqs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_snsMessage(t *testing.T) {
	const (
		uuid    = "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"
		prefix  = "arn:aws:sns:us-east-1:000000000000:"
		topic   = prefix + "t"
		app     = prefix + "endpoint/ADM/app/"
		subName = "Subscription "
	)

	for _, tt := range []struct{ name, in, want string }{
		{"a subscription ARN", subName + topic + ":" + uuid + " gone", subName + topic + ":" + normalized + " gone"},
		{"an endpoint ARN at the end", "Endpoint " + app + uuid, "Endpoint " + app + normalized},
		{"a UUID that runs on into a name", topic + ":" + uuid + "x", topic + ":" + uuid + "x"},
		{"a UUID with no topic before it", "id " + uuid, "id " + uuid},
		{"a topic named like a UUID", prefix + uuid, prefix + uuid},
	} {
		t.Run(tt.name, func(t *testing.T) { assert.Equal(t, tt.want, snsMessage(nil, tt.in)) })
	}
}

func Test_serviceOf(t *testing.T) {
	assert.Equal(t, serviceSQS, serviceOf[sqs.Options]())
	assert.Equal(t, serviceKMS, serviceOf[kms.Options]())
	assert.Panics(t, func() { serviceOf[http.Client]() }, "a call through no registered service's client")
}

func Test_snsEnvelope(t *testing.T) {
	const (
		topic       = "arn:aws:sns:us-east-1:000000000000:t"
		unsubscribe = "http://x/?SubscriptionArn=" + topic + ":"
	)

	l := labels{"m-1": labelOf("msg", 4)}
	envelope := `{"Type":"Notification","TopicArn":"` + topic + `","MessageId":"m-1",` +
		`"Timestamp":"2026-01-01T00:00:00.000Z","Signature":"abc","Message":"hi",` +
		`"UnsubscribeURL":"` + unsubscribe + `0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"}`
	want := func(id string) map[string]any {
		return map[string]any{
			"Type": "Notification", "TopicArn": topic, memberMessageID: id,
			"Timestamp": normalized, "Signature": normalized, "Message": "hi",
			"UnsubscribeURL": unsubscribe + normalized,
		}
	}

	assert.Equal(t, want("<msg@#4>"), snsEnvelope(l, envelope))
	assert.Equal(t, want(normalized), snsEnvelope(nil, envelope), "an id no publish of the case answered is normalized")
	assert.Equal(t, "raw", snsEnvelope(l, "raw"), "a raw body is compared as sent")
	assert.Equal(t, `{"a":1}`, snsEnvelope(l, `{"a":1}`), "JSON that is no envelope is compared as sent")
}

// Test_snsDelivery checks that a delivery case sees a server that delivers
// another message than its publish answered.
func Test_snsDelivery(t *testing.T) {
	t.Run("a publish that answers another id than it delivers differs", func(t *testing.T) {
		v := runAgainst(t, serviceSNS, newServer(t, nil), newServer(t, otherMessageID), "^sns/deliver/envelope$", 0)

		require.NotEmpty(t, v.New)
		assert.True(t, slices.ContainsFunc(v.New, func(d *Difference) bool {
			return d.Op == opFact && slices.ContainsFunc(d.Paths, func(p string) bool {
				return regexp.MustCompile(`Body\.MessageId$`).MatchString(p)
			})
		}), "the delivered envelope names an id no publish answered on b")
	})

	t.Run("generated filter cases differ nowhere against the same build", func(t *testing.T) {
		v := runAgainst(t, serviceSNS, newServer(t, nil), newServer(t, nil), "^sns/gen/filter/", 3)

		assert.Empty(t, v.New)
	})
}

// otherMessageID answers each Publish with a MessageId of its own, which no
// message the server delivers carries.
func otherMessageID(next http.Handler) http.Handler {
	var n atomic.Int64

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)

		body := rec.Body.Bytes()
		if bytes.Contains(body, []byte("<PublishResponse")) {
			body = messageID.ReplaceAll(body,
				[]byte("<MessageId>00000000-0000-4000-8000-"+leftPad(strconv.FormatInt(n.Add(1), 10))+"</MessageId>"))
		}

		maps.Copy(w.Header(), rec.Header())
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	})
}

var messageID = regexp.MustCompile(`<MessageId>[^<]*</MessageId>`)

func leftPad(s string) string {
	for len(s) < 12 {
		s = "0" + s
	}

	return s
}

// SNS delivers to SQS, and serves its signing certificate on a protocol route
// the gateway mounts.
var _ = serveGostack(serviceSNS, func() gostackServices {
	topics := gostacksns.New(nil, func(string) {})

	return gostackServices{
		regs:     []service.Registration{topics.Registration(), gostacksqs.New(nil, func(string) {}).Registration()},
		internal: topics.MountProtocol,
	}
})
