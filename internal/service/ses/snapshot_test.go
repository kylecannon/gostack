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

// A snapshot that is not valid is refused whole, by the check named in want,
// and leaves SES empty.
func Test_restore_refusesInvalid(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		give string
		want string
	}{
		{name: "not json", give: `{`, want: "ses snapshot"},
		{name: "other version", give: `{"v":2,"data":{"states":[]}}`, want: "version 2 is not 1"},
		{name: "state twice", give: `{"v":1,"data":{"states":[{"account":"a","region":"r","sent":1},` +
			`{"account":"a","region":"r","sent":1}]}}`, want: `region "r" appears twice`},
		{
			name: "negative counter",
			give: `{"v":1,"data":{"states":[{"account":"a","region":"r","sent":-1}]}}`,
			want: "a counter is negative",
		},
		{name: "unknown identity type", give: `{"v":1,"data":{"states":[{"account":"a","region":"r",` +
			`"identities":[{"name":"x","type":"Phone"}]}]}}`, want: `has type "Phone"`},
		{
			name: "missing active set",
			give: `{"v":1,"data":{"states":[{"account":"a","region":"r","active":"x"}]}}`,
			want: `the active rule set "x" does not exist`,
		},
		{
			name: "template twice", give: `{"v":1,"data":{"states":[{"account":"a","region":"r",` +
				`"templates":[{"name":"t","subject":"s"},{"name":"t","subject":"s"}]}]}}`,
			want: "a template has no name, or one that appears twice",
		},
		{
			name: "configuration set twice", give: `{"v":1,"data":{"states":[{"account":"a","region":"r",` +
				`"configSets":[{"name":"cs"},{"name":"cs"}]}]}}`,
			want: "a configuration set is null or appears twice",
		},
		{
			name: "rule set twice", give: `{"v":1,"data":{"states":[{"account":"a","region":"r",` +
				`"ruleSets":[{"name":"rs","created":"2024-01-01T00:00:00Z"},` +
				`{"name":"rs","created":"2024-01-01T00:00:00Z"}]}]}}`,
			want: "a rule set has no name, or one that appears twice",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			p := ses.New()
			require.NoError(t, p.Restore(bytes.NewReader([]byte(
				`{"v":1,"data":{"states":[{"account":"a","region":"r","sent":3}]}}`))))
			require.ErrorContains(t, p.Restore(bytes.NewReader([]byte(tt.give))), tt.want)

			var out bytes.Buffer
			require.NoError(t, p.Snapshot(&out))
			assert.JSONEq(t, `{"v":1,"data":{"states":[]}}`, out.String())
		})
	}
}

// everyKind is a snapshot that holds every kind SES keeps, each member set, in
// the form Snapshot writes it.
const everyKind = `{"v":1,"data":{"states":[{"account":"000000000000","region":"us-east-1",` +
	`"identities":[{"name":"a@b.c","type":"EmailAddress"},{"name":"b.c","type":"Domain"}],` +
	`"notifications":{"a@b.c":{"topics":{"Bounce":"arn:aws:sns:us-east-1:000000000000:t"},` +
	`"forwarding":false,"headers":{"Bounce":true}}},` +
	`"mailFrom":{"b.c":{"domain":"m.b.c","mxFailure":"RejectMessage"}},` +
	`"templates":[{"name":"t","subject":"s","text":"x","html":"<b>x</b>","created":"2024-01-01T00:00:00Z"}],` +
	`"configSets":[{"name":"cs","destinations":[{"Name":"d","Enabled":true,` +
	`"MatchingEventTypes":["send","delivery"],` +
	`"SNSDestination":{"TopicARN":"arn:aws:sns:us-east-1:000000000000:t"}}],"reputation":true}],` +
	`"ruleSets":[{"name":"rs","created":"2024-01-01T00:00:00Z","rules":[{"Name":"r","Enabled":true}]}],` +
	`"active":"rs","sent":2,"rejected":1}]}}`

// A restore of everyKind writes it back whole: no member of it is dropped as
// unknown.
func Test_restore_everyKind(t *testing.T) {
	t.Parallel()

	p := ses.New()
	require.NoError(t, p.Restore(bytes.NewReader([]byte(everyKind))))

	var out bytes.Buffer
	require.NoError(t, p.Snapshot(&out))
	assert.JSONEq(t, everyKind, out.String())
}

// Any snapshot Restore takes is written back the same after a second restore.
func FuzzRestore(f *testing.F) {
	f.Add([]byte(everyKind))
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
