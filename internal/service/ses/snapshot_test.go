package ses_test

import (
	"bytes"
	"testing"

	"github.com/kylecannon/gostack/internal/service/ses"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What SES keeps survives a snapshot and a restore into a new Provider, byte
// for byte; the mailbox does not, as in LocalStack.
func Test_snapshot_roundTrip(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	topic, _ := s.topicWithQueue("kept")

	s.sesOK("VerifyDomainIdentity", "Domain", "example.com")
	s.sendEmail()
	s.sesOK("SetIdentityNotificationTopic", "Identity", sender, "NotificationType", "Bounce", "SnsTopic", topic)
	s.sesOK("SetIdentityMailFromDomain", "Identity", "example.com", "MailFromDomain", "mail.example.com")
	s.sesOK("CreateTemplate", "Template.TemplateName", "t", "Template.SubjectPart", "s", "Template.TextPart", "x")
	s.sesOK("CreateConfigurationSet", "ConfigurationSet.Name", "cs")
	s.sesOK("CreateConfigurationSetEventDestination", "ConfigurationSetName", "cs", "EventDestination.Name", "d",
		"EventDestination.MatchingEventTypes.member.1", "send", "EventDestination.SNSDestination.TopicARN", topic)
	s.sesOK("CreateReceiptRuleSet", "RuleSetName", "rs")
	s.sesOK("CreateReceiptRule", "RuleSetName", "rs", "Rule.Name", "r")
	s.sesOK("SetActiveReceiptRuleSet", "RuleSetName", "rs")

	var first bytes.Buffer
	require.NoError(t, s.ses.Snapshot(&first))

	restored := newStack(t)
	require.NoError(t, restored.ses.Restore(bytes.NewReader(first.Bytes())))

	var second bytes.Buffer
	require.NoError(t, restored.ses.Snapshot(&second))
	require.Equal(t, first.String(), second.String())

	assert.Contains(t, restored.sesOK("ListIdentities").body, "<member>"+sender+"</member>")
	assert.Equal(t, "1", restored.sesOK("GetSendQuota").field("SentLast24Hours"))
	assert.Equal(t, "s", restored.sesOK("GetTemplate", "TemplateName", "t").field("SubjectPart"))
	assert.Equal(t, topic, restored.sesOK("DescribeConfigurationSet", "ConfigurationSetName", "cs",
		"ConfigurationSetAttributeNames.member.1", "eventDestinations").field("TopicARN"))
	assert.Equal(t, "rs", restored.sesOK("DescribeActiveReceiptRuleSet").field("Name"))
	assert.Equal(t, topic, restored.sesOK("GetIdentityNotificationAttributes",
		"Identities.member.1", sender).field("BounceTopic"))

	box, _ := restored.mail("/_aws/ses")
	assert.Empty(t, box.Messages)
}

// A snapshot that is not valid is refused whole and leaves SES empty.
func Test_restore_refusesInvalid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		give string
	}{
		{name: "not json", give: `{`},
		{name: "other version", give: `{"v":2,"data":{"states":[]}}`},
		{name: "state twice", give: `{"v":1,"data":{"states":[{"account":"a","region":"r","sent":1},` +
			`{"account":"a","region":"r","sent":1}]}}`},
		{name: "negative counter", give: `{"v":1,"data":{"states":[{"account":"a","region":"r","sent":-1}]}}`},
		{name: "unknown identity type", give: `{"v":1,"data":{"states":[{"account":"a","region":"r",` +
			`"identities":[{"name":"x","type":"Phone"}]}]}}`},
		{name: "missing active set", give: `{"v":1,"data":{"states":[{"account":"a","region":"r","active":"x"}]}}`},
		{name: "template twice", give: `{"v":1,"data":{"states":[{"account":"a","region":"r",` +
			`"templates":[{"Name":"t"},{"Name":"t"}]}]}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			p := ses.New()
			require.NoError(t, p.Restore(bytes.NewReader([]byte(
				`{"v":1,"data":{"states":[{"account":"a","region":"r","sent":3}]}}`))))
			require.Error(t, p.Restore(bytes.NewReader([]byte(tt.give))))

			var out bytes.Buffer
			require.NoError(t, p.Snapshot(&out))
			assert.JSONEq(t, `{"v":1,"data":{"states":[]}}`, out.String())
		})
	}
}

// Any snapshot Restore takes is written back the same after a second restore.
func FuzzRestore(f *testing.F) {
	f.Add([]byte(`{"v":1,"data":{"states":[{"account":"000000000000","region":"us-east-1",` +
		`"identities":[{"name":"a@b.c","type":"EmailAddress"},{"name":"b.c","type":"Domain"}],` +
		`"notifications":{"a@b.c":{"Topics":{"Bounce":"arn:aws:sns:us-east-1:000000000000:t"},"Forwarding":false}},` +
		`"mailFrom":{"b.c":{"Domain":"m.b.c","MXFailure":"UseDefaultValue"}},` +
		`"templates":[{"Name":"t","Subject":"s","Text":"x","Created":"2024-01-01T00:00:00Z"}],` +
		`"configSets":[{"Name":"cs","Destinations":[{"Name":"d","MatchingEventTypes":["send"]}]}],` +
		`"ruleSets":[{"Name":"rs","Rules":[{"Name":"r"}]}],"active":"rs","sent":2,"rejected":1}]}}`))
	f.Add([]byte(`{"v":1,"data":{"states":[]}}`))

	f.Fuzz(func(t *testing.T, data []byte) {
		p := ses.New()
		if p.Restore(bytes.NewReader(data)) != nil {
			return
		}

		var first, second bytes.Buffer
		require.NoError(t, p.Snapshot(&first))

		q := ses.New()
		require.NoError(t, q.Restore(bytes.NewReader(first.Bytes())))
		require.NoError(t, q.Snapshot(&second))
		require.Equal(t, first.String(), second.String())
	})
}
