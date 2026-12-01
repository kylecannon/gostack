package main

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const snsNS = "http://sns.amazonaws.com/doc/2010-03-31/"

func Test_xmlTree(t *testing.T) {
	body := `<?xml version="1.0"?>
<GetTopicAttributesResponse xmlns="` + snsNS + `">
  <GetTopicAttributesResult>
    <Attributes>
      <entry><key>b</key><value>2</value></entry>
      <entry><key>a</key><value></value></entry>
    </Attributes>
    <Topics><member><TopicArn>x</TopicArn></member><member><TopicArn>y</TopicArn></member></Topics>
    <One><member><TopicArn>z</TopicArn></member></One>
    <Empty/>
  </GetTopicAttributesResult>
  <ResponseMetadata><RequestId>r1</RequestId></ResponseMetadata>
</GetTopicAttributesResponse>`

	got, err := xmlTree([]byte(body))
	require.NoError(t, err)

	want := map[string]any{"GetTopicAttributesResponse": map[string]any{
		"@xmlns": snsNS,
		"GetTopicAttributesResult": map[string]any{
			"Attributes": map[string]any{"a": "", "b": "2"},
			"Topics": map[string]any{"member": []any{
				map[string]any{"TopicArn": "x"}, map[string]any{"TopicArn": "y"},
			}},
			"One":   map[string]any{"member": map[string]any{"TopicArn": "z"}},
			"Empty": "",
		},
		"ResponseMetadata": map[string]any{"RequestId": "r1"},
	}}
	assert.Equal(t, want, got)

	dup, err := xmlTree([]byte(`<R><M><entry><key>k</key><value>1</value></entry>` +
		`<entry><key>k</key><value>2</value></entry></M></R>`))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"R": map[string]any{"M": map[string]any{"entry": []any{
		map[string]any{"key": "k", "value": "1"}, map[string]any{"key": "k", "value": "2"},
	}}}}, dup, "a repeated key is kept as the entries it came in")

	for _, bad := range []string{"", "<a>", "<a></b>", "just text"} {
		_, err := xmlTree([]byte(bad))
		assert.ErrorIs(t, err, errXMLBody, bad)
	}
}

// snsAnswer is the compared answer of one SNS response.
func snsAnswer(t *testing.T, op string, status int, header http.Header, body string) any {
	t.Helper()

	s := newSession(&side{label: "a"}, serviceSNS)
	w := s.wire(op, &capture{status: status, header: header, body: []byte(body)})

	return toTree(Answer{Wire: w})
}

// Test_wireSNS checks the XML wire comparison: the request id in the body and
// the header, and the ids SNS chooses, are checked for presence only; every
// other member is compared.
func Test_wireSNS(t *testing.T) {
	headers := func(id string) http.Header {
		return http.Header{"Content-Type": {"text/xml"}, "X-Amzn-Requestid": {id}}
	}
	publish := func(id, msgID string) string {
		return `<PublishResponse xmlns="` + snsNS + `"><PublishResult><MessageId>` + msgID +
			`</MessageId></PublishResult><ResponseMetadata><RequestId>` + id +
			`</RequestId></ResponseMetadata></PublishResponse>`
	}

	base := snsAnswer(t, "Publish", http.StatusOK, headers("r1"), publish("r1", "m1"))
	assert.Empty(t, diffPaths(base, snsAnswer(t, "Publish", http.StatusOK, headers("r2"), publish("r2", "m2")), "", nil),
		"the request id and message id differ on every call")
	assert.Equal(t, []string{".Wire.Body.PublishResponse.ResponseMetadata.RequestId: only a has it"},
		diffPaths(base, snsAnswer(t, "Publish", http.StatusOK, headers("r1"),
			strings.Replace(publish("r1", "m1"), "<RequestId>r1</RequestId>", "<Other/>", 1)), "", nil)[1:],
		"a missing request id is a difference")
	assert.Equal(t, []string{".Wire.Body.PublishResponse.@xmlns"},
		diffPaths(base, snsAnswer(t, "Publish", http.StatusOK, headers("r1"),
			strings.Replace(publish("r1", "m1"), snsNS, "other", 1)), "", nil))

	errBody := func(id, msg string) string {
		return `<ErrorResponse xmlns="` + snsNS + `"><Error><Type>Sender</Type><Code>NotFound</Code><Message>` + msg +
			`</Message></Error><RequestId>` + id + `</RequestId></ErrorResponse>`
	}
	failed := snsAnswer(t, "GetTopicAttributes", http.StatusNotFound, headers("r1"), errBody("r1", "Topic does not exist"))
	assert.Empty(t, diffPaths(failed, snsAnswer(t, "GetTopicAttributes", http.StatusNotFound, headers("r2"),
		errBody("r2", "Topic does not exist")), "", nil))
	assert.Equal(t, []string{wireMessageXML}, diffPaths(failed, snsAnswer(t, "GetTopicAttributes",
		http.StatusNotFound, headers("r1"), errBody("r1", "other")), "", nil))

	sub := func(arn string) string {
		return `<SubscribeResponse><SubscribeResult><SubscriptionArn>` + arn +
			`</SubscriptionArn></SubscribeResult></SubscribeResponse>`
	}
	const topic = "arn:aws:sns:us-east-1:000000000000:t"

	subA := snsAnswer(t, "Subscribe", http.StatusOK, headers("r"), sub(topic+":11111111-2222"))
	assert.Empty(t, diffPaths(subA, snsAnswer(t, "Subscribe", http.StatusOK, headers("r"), sub(topic+":33333333-4444")), "", nil))
	assert.NotEmpty(t, diffPaths(subA, snsAnswer(t, "Subscribe", http.StatusOK, headers("r"), sub(topic+"2:11111111-2222")), "", nil),
		"the topic part of a subscription ARN is compared")
	assert.NotEmpty(t, diffPaths(
		snsAnswer(t, "Subscribe", http.StatusOK, headers("r"), sub("pending confirmation")),
		snsAnswer(t, "Subscribe", http.StatusOK, headers("r"), sub("PendingConfirmation")), "", nil))
}

// Test_knownXML checks that a member entry and a pattern entry read a query
// protocol answer on the wire as they read a JSON one.
func Test_knownXML(t *testing.T) {
	assert.Contains(t, memberViews("GetTopicAttributes", "Output.Attributes.Policy"),
		".Wire.Body.GetTopicAttributesResponse.GetTopicAttributesResult.Attributes.Policy")
	assert.Contains(t, memberViews("Publish", errorCode), ".Wire.Body.ErrorResponse.Error.Code")

	fail := func(code, msg string) *Answer {
		return &Answer{
			Error: &APIError{Code: code, Message: msg},
			Wire: &wireAnswer{Status: 400, Body: map[string]any{"ErrorResponse": map[string]any{
				"Error": map[string]any{"Code": code, "Message": msg},
			}}},
		}
	}
	d := Difference{ID: "sns/x#1", Case: "sns/x", Op: "Publish", A: fail("InvalidParameter", "m"), B: fail("Other", "m")}
	d.Paths = diffPaths(toTree(*d.A), toTree(*d.B), "", nil)

	known, err := parseKnown(serviceSNS, []byte("- member: Error.Code\n  op: Publish\n  a: InvalidParameter\n"+
		"  b: Other\n  reason: localstack-defect\n  note: n\n"))
	require.NoError(t, err)

	v := judge([]Difference{d}, &knownList{calls: map[string]*Known{}, shared: known}, map[string]bool{"sns/x": true})
	assert.Len(t, v.Known, 1, "the error code is covered decoded and in the XML body")

	a, b, ok := messages(&Difference{A: fail("C", "one"), B: fail("C", "two")}, wireMessageXML)
	assert.True(t, ok)
	assert.Equal(t, [2]string{"one", "two"}, [2]string{a, b})
}
