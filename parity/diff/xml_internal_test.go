package main

import (
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const snsNS = "http://sns.amazonaws.com/doc/2010-03-31/"

// Member and element names the SNS tests read more than once.
const (
	epMember         = "EndpointArn"
	targetMember     = "TargetArn"
	subMember        = "SubscriptionArn"
	attrsMember      = "Attributes"
	nextTokenXML     = "nextToken"
	optedOutResponse = "ListPhoneNumbersOptedOutResponse"
	optedOutResult   = "ListPhoneNumbersOptedOutResult"
)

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

	const arn = "TopicArn"

	want := map[string]any{"GetTopicAttributesResponse": map[string]any{
		"@xmlns": snsNS,
		"GetTopicAttributesResult": map[string]any{
			"Attributes": map[string]any{"a": "", "b": "2"},
			"Topics":     []any{map[string]any{arn: "x"}, map[string]any{arn: "y"}},
			"One":        []any{map[string]any{arn: "z"}},
			"Empty":      "",
		},
		"ResponseMetadata": map[string]any{"RequestId": "r1"},
	}}
	assert.Equal(t, want, got, "a member-only wrapper is a list, as the SDK decodes it")

	dup, err := xmlTree([]byte(`<R><M><entry><key>k</key><value>1</value></entry>` +
		`<entry><key>k</key><value>2</value></entry></M></R>`))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"R": map[string]any{"M": map[string]any{"entry": []any{
		map[string]any{xmlKey: "k", xmlValue: "1"}, map[string]any{xmlKey: "k", xmlValue: "2"},
	}}}}, dup, "a repeated key is kept as the entries it came in")

	texts, err := xmlTree([]byte(`<R><M>t<entry><key>k</key><value>1</value></entry></M>` +
		`<L>t<member>1</member></L></R>`))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"R": map[string]any{
		"M": map[string]any{xmlText: "t", "entry": map[string]any{xmlKey: "k", xmlValue: "1"}},
		"L": map[string]any{xmlText: "t", "member": "1"},
	}}, texts, "an element that holds text beside its entries or members stays an object")

	trailed, err := xmlTree([]byte("<a/>\n<!-- c -->\n"))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"a": ""}, trailed)

	nested, err := xmlTree([]byte(`<R><One><member><member>a</member></member></One>` +
		`<Two><member><member>a</member><member>b</member></member></Two>` +
		`<Map><entry><key>k</key><value><member>v</member></value></entry></Map></R>`))
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"R": map[string]any{
		"One": []any{[]any{"a"}},
		"Two": []any{[]any{"a", "b"}},
		"Map": map[string]any{"k": []any{"v"}},
	}}, nested, "a one-element list of lists keeps both levels")

	for _, bad := range []string{
		"", "<a>", "<a></b>", "just text", "<a/>x", "<a/><b/>", "x<a/>", `<?xml version="1.0"?>x<a/>`,
	} {
		_, err := xmlTree([]byte(bad))
		assert.ErrorIs(t, err, errXMLBody, bad)
	}
}

// Test_emptyLists checks that an empty XML element takes the type its
// decoded member has: a list where the SDK decoded an empty list, matched by
// name ignoring case, and its text anywhere else.
func Test_emptyLists(t *testing.T) {
	body := func() map[string]any {
		tree, err := xmlTree([]byte(`<ListPhoneNumbersOptedOutResponse><ListPhoneNumbersOptedOutResult>` +
			`<phoneNumbers/><nextToken></nextToken><Nested><member><L/></member></Nested>` +
			`</ListPhoneNumbersOptedOutResult></ListPhoneNumbersOptedOutResponse>`))
		require.NoError(t, err)

		m, ok := tree.(map[string]any)
		require.True(t, ok)

		return m
	}
	decoded := map[string]any{
		"PhoneNumbers": []any{}, memberNextToken: "", "Nested": []any{map[string]any{"L": []any{}}},
	}

	got := body()
	emptyLists(snsRules, opOptedOut, got, decoded)
	assert.Equal(t, map[string]any{optedOutResponse: map[string]any{
		optedOutResult: map[string]any{
			"phoneNumbers": []any{}, nextTokenXML: "", "Nested": []any{map[string]any{"L": []any{}}},
		},
	}}, got)

	untouched := body()
	emptyLists(snsRules, opPublish, untouched, decoded)
	assert.Equal(t, body(), untouched, "another operation's envelope is not read")
	emptyLists(snsRules, opOptedOut, untouched, nil)
	assert.Equal(t, body(), untouched, "an error answer has no decoded output")
}

// Test_snsRules checks the SNS rules: each is anchored to the root of a
// request or decoded answer and to <Op>Response.<Op>Result, so a user's
// attribute of the same name is compared.
func Test_snsRules(t *testing.T) {
	const (
		endpoint = "arn:aws:sns:us-east-1:000000000000:endpoint/GCM/app/11111111-2222-3333-4444-555555555555"
		masked   = "arn:aws:sns:us-east-1:000000000000:endpoint/GCM/app/" + normalized
		topic    = "arn:aws:sns:us-east-1:000000000000:t"
	)

	norm := func(op string, v any) any { return normalize(serviceSNS, op, v) }

	assert.Equal(t, map[string]any{epMember: masked}, norm("CreatePlatformEndpoint",
		map[string]any{epMember: endpoint}))
	assert.Equal(t, map[string]any{"CreatePlatformEndpointResponse": map[string]any{
		"CreatePlatformEndpointResult": map[string]any{epMember: masked},
	}}, norm("CreatePlatformEndpoint", map[string]any{"CreatePlatformEndpointResponse": map[string]any{
		"CreatePlatformEndpointResult": map[string]any{epMember: endpoint},
	}}))
	assert.Equal(t, map[string]any{"Endpoints": []any{map[string]any{epMember: masked}}},
		norm("ListEndpointsByPlatformApplication",
			map[string]any{"Endpoints": []any{map[string]any{epMember: endpoint}}}))
	assert.Equal(t, map[string]any{targetMember: masked}, norm(opPublish, map[string]any{targetMember: endpoint}))
	assert.Equal(t, map[string]any{targetMember: topic}, norm(opPublish, map[string]any{targetMember: topic}),
		"a topic ARN is compared whole")

	user := map[string]any{attrsMember: map[string]any{
		epMember: endpoint, subMember: topic + ":x", memberNextToken: "n",
	}}
	assert.Equal(t, user, norm("CreatePlatformEndpoint", maps.Clone(user)), "a user attribute is compared")
	assert.Equal(t, map[string]any{"MessageAttributes": map[string]any{memberNextToken: "n"}},
		norm(opPublish, map[string]any{"MessageAttributes": map[string]any{memberNextToken: "n"}}))
	assert.Equal(t, map[string]any{epMember: endpoint}, norm("GetTopicAttributes",
		map[string]any{epMember: endpoint}), "the rule holds for its operations only")

	assert.Equal(t, map[string]any{memberNextToken: normalized}, norm("ListTopics", map[string]any{memberNextToken: "a"}))
	assert.Equal(t, map[string]any{optedOutResponse: map[string]any{
		optedOutResult: map[string]any{nextTokenXML: normalized},
	}}, norm("ListPhoneNumbersOptedOut", map[string]any{optedOutResponse: map[string]any{
		optedOutResult: map[string]any{nextTokenXML: "+1555"},
	}}))
	assert.Equal(t, map[string]any{attrsMember: map[string]any{subMember: topic + ":" + normalized}},
		norm("GetSubscriptionAttributes", map[string]any{attrsMember: map[string]any{subMember: topic + ":u"}}))

	assert.Equal(t,
		"Invalid parameter: Token Reason: Endpoint "+masked+" already exists with the same Token (planted)",
		normalizeMessage(serviceSNS, nil,
			"Invalid parameter: Token Reason: Endpoint "+endpoint+" already exists with the same Token (planted)"))
	assert.Equal(t, "Topic does not exist", normalizeMessage(serviceSNS, nil, "Topic does not exist"))
}

func Test_canonicalJSON(t *testing.T) {
	assert.Equal(t, canonicalJSON(`{"b": [1, {"d": 2, "c": 1}], "a": "x"}`),
		canonicalJSON(`{"a":"x","b":[1,{"c":1,"d":2}]}`), "spacing and member order are not compared")
	assert.NotEqual(t, canonicalJSON(`{"a":[1,2]}`), canonicalJSON(`{"a":[2,1]}`), "list order is compared")
	assert.Equal(t, "not json", canonicalJSON("not json"), "a string that is not JSON is compared as sent")
	assert.Equal(t, 1, canonicalJSON(1))
}

// snsAnswer is the compared answer of one SNS response.
func snsAnswer(t *testing.T, op string, status int, header http.Header, body string) any {
	t.Helper()

	s := newSession(&side{label: "a"}, serviceSNS)
	w := s.wire(serviceSNS, op, &capture{status: status, header: header, body: []byte(body)}, nil)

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

	subscribed := func(arn string) any {
		return snsAnswer(t, "Subscribe", http.StatusOK, headers("r"), sub(arn))
	}

	subA := subscribed(topic + ":11111111-2222")
	assert.Empty(t, diffPaths(subA, subscribed(topic+":33333333-4444"), "", nil))
	assert.NotEmpty(t, diffPaths(subA, subscribed(topic+"2:11111111-2222"), "", nil),
		"the topic part of a subscription ARN is compared")
	assert.NotEmpty(t, diffPaths(subscribed("pending confirmation"), subscribed("PendingConfirmation"), "", nil))
}

// Test_knownXML checks that a member entry and a pattern entry read a query
// protocol answer on the wire as they read a JSON one.
func Test_knownXML(t *testing.T) {
	assert.Contains(t, memberViews(snsRules, "GetTopicAttributes", "Output.Attributes.Policy"),
		".Wire.Body.GetTopicAttributesResponse.GetTopicAttributesResult.Attributes.Policy")
	assert.Contains(t, memberViews(snsRules, "CheckIfPhoneNumberIsOptedOut", "Output.IsOptedOut"),
		".Wire.Body.CheckIfPhoneNumberIsOptedOutResponse.CheckIfPhoneNumberIsOptedOutResult.isOptedOut",
		"a member is read on the wire by its wire name")
	assert.Contains(t, memberViews(snsRules, "Publish", errorCode), ".Wire.Body.ErrorResponse.Error.Code")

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
