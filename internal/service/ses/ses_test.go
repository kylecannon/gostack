package ses_test

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	messageIDPattern = regexp.MustCompile(
		`^[0-9a-f]{16}-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}-[0-9a-f]{6}$`)
	mailTimePattern  = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d$`)
	eventTimePattern = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{6}\+00:00$`)
)

// A sent email is kept in LocalStack's shape, its keys in LocalStack's order,
// served at both paths and deleted by id or whole.
func Test_sendEmail_mailbox(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	id := s.sendEmail("Destination.CcAddresses.member.1", "cc@example.com")
	require.Regexp(t, messageIDPattern, id)

	box, raw := s.mail("/_aws/ses")
	require.Len(t, box.Messages, 1)

	stamp, _ := box.Messages[0]["Timestamp"].(string)
	require.Regexp(t, mailTimePattern, stamp)

	want := `{"messages":[{"Id":"` + id + `","Region":"us-east-1",` +
		`"Destination":{"ToAddresses":["recipient@example.com"],` +
		`"CcAddresses":["cc@example.com"]},"Source":"sender@example.com","Subject":"hello",` +
		`"Body":{"text_part":"text body","html_part":null},"Timestamp":"` + stamp + `"}]}`
	require.Equal(t, want, raw)

	_, same := s.mail("/_gostack/services/ses/messages")
	require.Equal(t, raw, same)

	other := s.sendEmail()

	s.deleteMail("/_aws/ses?id=" + id)
	box, _ = s.mail("/_aws/ses")
	require.Len(t, box.Messages, 1)
	assert.Equal(t, other, box.Messages[0]["Id"])

	s.deleteMail("/_gostack/services/ses/messages")
	box, _ = s.mail("/_aws/ses")
	assert.Empty(t, box.Messages)
}

// The mailbox is narrowed by id and by source, an empty filter being none, as
// in LocalStack.
func Test_mailbox_filters(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	id := s.sendEmail()
	other := s.sendEmail()

	tests := []struct {
		name    string
		give    string
		wantIDs []string
	}{
		{name: "no filter", give: "/_aws/ses", wantIDs: []string{id, other}},
		{name: "empty filters", give: "/_aws/ses?id=&email=", wantIDs: []string{id, other}},
		{name: "by id", give: "/_aws/ses?id=" + other, wantIDs: []string{other}},
		{name: "by source", give: "/_aws/ses?email=" + sender, wantIDs: []string{id, other}},
		{name: "by other source", give: "/_aws/ses?email=nobody@example.com", wantIDs: nil},
		{
			name: "by id and source", give: "/_gostack/services/ses/messages?id=" + id + "&email=" + sender,
			wantIDs: []string{id},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			box, _ := s.mail(tt.give)

			var ids []string
			for _, m := range box.Messages {
				got, _ := m["Id"].(string)
				ids = append(ids, got)
			}

			assert.Equal(t, tt.wantIDs, ids)
		})
	}
}

// SendTemplatedEmail and SendRawEmail are kept in their own shapes; a raw
// email with no Source is sent from its From line, to its Destinations and its
// To, CC and BCC headers.
func Test_sendTemplatedAndRaw_mailbox(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	s.sesOK("VerifyEmailIdentity", "EmailAddress", sender)
	s.sesOK("CreateTemplate", "Template.TemplateName", "greet", "Template.SubjectPart", "hi {{name}}",
		"Template.TextPart", "hello {{name}}")

	templated := s.sesOK("SendTemplatedEmail", "Source", sender, "Destination.ToAddresses.member.1", recipient,
		"Template", "greet", "TemplateData", `{"name":"ann"}`).field("MessageId")

	rawData := "From: Sender <" + sender + ">\nTo: a@example.com, B <b@example.com>\nCc: c@example.com\n" +
		"Subject: raw\n\nbody\n"
	raw := s.sesOK("SendRawEmail", "RawMessage.Data", b64(rawData),
		"Destinations.member.1", "d@example.com").field("MessageId")

	_, listing := s.mail("/_aws/ses?id=" + templated)

	var box struct {
		Messages []json.RawMessage `json:"messages"`
	}

	require.NoError(t, json.Unmarshal([]byte(listing), &box))
	require.Len(t, box.Messages, 1)

	stamp := regexp.MustCompile(`"Timestamp":"([^"]+)"`).FindStringSubmatch(string(box.Messages[0]))[1]
	assert.JSONEq(t, `{"Id":"`+templated+`","Region":"us-east-1","Source":"sender@example.com","Template":"greet",`+
		`"TemplateData":"{\"name\":\"ann\"}","Destination":{"ToAddresses":["recipient@example.com"]},`+
		`"Timestamp":"`+stamp+`"}`, string(box.Messages[0]))
	assert.True(t, strings.HasPrefix(string(box.Messages[0]), `{"Id":`))

	rawBox, _ := s.mail("/_aws/ses?id=" + raw)
	require.Len(t, rawBox.Messages, 1)
	assert.Equal(t, "Sender <"+sender+">", rawBox.Messages[0]["Source"])
	assert.Equal(t, rawData, rawBox.Messages[0]["RawData"])
	assert.NotContains(t, rawBox.Messages[0], "Destination")

	// 1 templated recipient, then the Destinations and the 3 header addresses.
	quota := s.sesOK("GetSendQuota")
	assert.Equal(t, "5", quota.field("SentLast24Hours"))
}

// Tag validation comes first, with LocalStack's messages.
func Test_sendEmail_tags(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	s.sesOK("VerifyEmailIdentity", "EmailAddress", sender)

	long := strings.Repeat("a", 256)
	tests := []struct {
		name      string
		giveName  string
		giveValue string
		wantMsg   string
	}{
		{name: "empty name", giveName: "", giveValue: "v", wantMsg: "The tag name must be specified."},
		{name: "empty value", giveName: "n", giveValue: "", wantMsg: "The tag value must be specified."},
		{name: "long name", giveName: long, giveValue: "v", wantMsg: "Tag name cannot exceed 255 characters."},
		{
			name: "bad name", giveName: "a:b", giveValue: "v",
			wantMsg: "Invalid tag name <a:b>: only alphanumeric ASCII characters, '_',  '-' are allowed.",
		},
		{name: "long value", giveName: "n", giveValue: long, wantMsg: "Tag value cannot exceed 255 characters."},
		{
			name: "bad value", giveName: "n", giveValue: "a:b",
			wantMsg: "Invalid tag value <a:b>: only alphanumeric ASCII characters, '_',  '-' , '.', '@' are allowed.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r := s.sesErr("InvalidParameterValue", "SendEmail", "Source", "unverified@other.org",
				"Destination.ToAddresses.member.1", recipient, "Message.Subject.Data", "s",
				"Message.Body.Text.Data", "b", "Tags.member.1.Name", tt.giveName, "Tags.member.1.Value", tt.giveValue)
			assert.Equal(t, tt.wantMsg, unescape(r.field("Message")))
		})
	}

	// A ses: name skips the name check.
	s.sendEmail("Tags.member.1.Name", "ses:feedback-id-a", "Tags.member.1.Value", "campaign")
}

// An unverified source is rejected and counted; the quota counts recipients.
func Test_sendEmail_counters(t *testing.T) {
	t.Parallel()

	s := newStack(t)

	r := s.sesErr("MessageRejected", "SendEmail", "Source", sender, "Destination.ToAddresses.member.1", recipient,
		"Message.Subject.Data", "s", "Message.Body.Text.Data", "b")
	assert.Equal(t, "Email address not verified "+sender, r.field("Message"))

	s.sesOK("VerifyDomainIdentity", "Domain", "Example.COM")
	s.sendEmail("Destination.BccAddresses.member.1", "bcc@example.com")

	s.sesErr("InvalidParameterValue", "SendEmail", "Source", sender, "Destination.ToAddresses.member.1", "nodomain",
		"Message.Subject.Data", "s", "Message.Body.Text.Data", "b")

	assert.Equal(t, "2", s.sesOK("GetSendQuota").field("SentLast24Hours"))

	stats := s.sesOK("GetSendStatistics")
	assert.Equal(t, "2", stats.field("DeliveryAttempts"))
	assert.Equal(t, "1", stats.field("Rejects"))

	assert.Contains(t, s.sesOK("ListIdentities").body, "<member>example.com</member>")
	assert.Contains(t, s.sesOK("ListIdentities", "IdentityType", "EmailAddress").body,
		"<member>"+sender+"</member>")
	assert.NotContains(t, s.sesOK("ListIdentities", "IdentityType", "Domain").body, sender)
	s.sesErr("ValidationError", "ListIdentities", "IdentityType", "Other")
}

// A configuration set's SNS event destination gets the validation message
// when it is made, then the Send and Delivery events of each send.
func Test_eventDestination_publishes(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	topic, queue := s.topicWithQueue("events")

	s.sesOK("CreateConfigurationSet", "ConfigurationSet.Name", "cs")
	s.sesErr("ConfigurationSetAlreadyExists", "CreateConfigurationSet", "ConfigurationSet.Name", "cs")
	s.sesOK("CreateConfigurationSetEventDestination", "ConfigurationSetName", "cs",
		"EventDestination.Name", "dest", "EventDestination.Enabled", "true",
		"EventDestination.MatchingEventTypes.member.1", "send",
		"EventDestination.MatchingEventTypes.member.2", "delivery",
		"EventDestination.SNSDestination.TopicARN", topic)

	described := s.sesOK("DescribeConfigurationSet", "ConfigurationSetName", "cs",
		"ConfigurationSetAttributeNames.member.1", "eventDestinations")
	assert.Equal(t, topic, described.field("TopicARN"))
	assert.Empty(t, s.sesOK("DescribeConfigurationSet", "ConfigurationSetName", "cs").field("TopicARN"))

	id := s.sendEmail("ConfigurationSetName", "cs", "Tags.member.1.Name", "custom-tag",
		"Tags.member.1.Value", "v1")

	bodies := s.receive(queue, 3)
	assert.Equal(t, "Successfully validated SNS topic for Amazon SES event publishing.", bodies[0])

	var send, delivery sesEvent

	require.True(t, strings.HasPrefix(bodies[1], `{"eventType":"Send","mail":{"timestamp":`), bodies[1])
	require.NoError(t, json.Unmarshal([]byte(bodies[1]), &send))
	require.True(t, strings.HasPrefix(bodies[2], `{"eventType":"Delivery",`), bodies[2])
	require.NoError(t, json.Unmarshal([]byte(bodies[2]), &delivery))

	for _, ev := range []string{bodies[1], bodies[2]} {
		assert.Contains(t, ev, `"messageId":"`+id+`"`)
	}

	assert.Regexp(t, eventTimePattern, send.Mail.Timestamp)
	assert.Equal(t, sender, send.Mail.Source)
	assert.Equal(t, "arn:aws:ses:us-east-1:000000000000:identity/"+sender, send.Mail.SourceArn)
	assert.Equal(t, testAccount, send.Mail.SendingAccountID)
	assert.Equal(t, []string{recipient}, send.Mail.Destination)
	assert.Equal(t, map[string][]string{"custom-tag": {"v1"}}, send.Mail.Tags)
	assert.True(t, strings.HasSuffix(bodies[1], `"},"send":{}}`), "sourceArn is last in mail: %s", bodies[1])

	require.NotNil(t, delivery.Delivery)
	assert.Equal(t, []string{recipient}, delivery.Delivery.Recipients)
	assert.Regexp(t, eventTimePattern, delivery.Delivery.Timestamp)

	// A deleted topic drops the events and the send still succeeds.
	s.snsOK("DeleteTopic", "TopicArn", topic)
	s.sendEmail("ConfigurationSetName", "cs")

	s.sesErr("EventDestinationDoesNotExist", "DeleteConfigurationSetEventDestination",
		"ConfigurationSetName", "cs", "EventDestinationName", "nothing")
	s.sesOK("DeleteConfigurationSetEventDestination", "ConfigurationSetName", "cs", "EventDestinationName", "dest")
	s.sesOK("DeleteConfigurationSet", "ConfigurationSetName", "cs")
	s.sesErr("ConfigurationSetDoesNotExist", "DeleteConfigurationSet", "ConfigurationSetName", "cs")
}

// Test_eventDestination_orderAndRepeats checks that a destination publishes
// Send, then Delivery, once each, whatever the order or repeats of its
// MatchingEventTypes, as LocalStack's notify_event_destinations does.
func Test_eventDestination_orderAndRepeats(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	topic, queue := s.topicWithQueue("events")

	s.sesOK("CreateConfigurationSet", "ConfigurationSet.Name", "cs")
	s.sesOK("CreateConfigurationSetEventDestination", "ConfigurationSetName", "cs",
		"EventDestination.Name", "dest", "EventDestination.Enabled", "true",
		"EventDestination.MatchingEventTypes.member.1", "delivery",
		"EventDestination.MatchingEventTypes.member.2", "send",
		"EventDestination.MatchingEventTypes.member.3", "delivery",
		"EventDestination.SNSDestination.TopicARN", topic)

	s.sendEmail("ConfigurationSetName", "cs")
	// A marker after the events: anything published twice lands before it.
	s.snsOK("Publish", "TopicArn", topic, "Message", "end")

	bodies := s.receive(queue, 4)
	assert.True(t, strings.HasPrefix(bodies[1], `{"eventType":"Send",`), bodies[1])
	assert.True(t, strings.HasPrefix(bodies[2], `{"eventType":"Delivery",`), bodies[2])
	assert.Equal(t, "end", bodies[3])
}

// sesEvent is an event SES publishes to an event destination's topic.
type sesEvent struct {
	EventType string         `json:"eventType"`
	Mail      eventMail      `json:"mail"`
	Delivery  *eventDelivery `json:"delivery"`
}

type eventMail struct {
	Timestamp        string              `json:"timestamp"`
	Source           string              `json:"source"`
	SourceArn        string              `json:"sourceArn"`
	SendingAccountID string              `json:"sendingAccountId"`
	Destination      []string            `json:"destination"`
	MessageID        string              `json:"messageId"`
	Tags             map[string][]string `json:"tags"`
}

type eventDelivery struct {
	Recipients []string `json:"recipients"`
	Timestamp  string   `json:"timestamp"`
}

// An event destination whose topic does not exist is refused; a missing
// configuration set is refused after the topic is sent the validation message.
func Test_eventDestination_errors(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	topic, queue := s.topicWithQueue("checks")
	missing := "arn:aws:sns:us-east-1:000000000000:missing"

	s.sesOK("CreateConfigurationSet", "ConfigurationSet.Name", "cs")
	r := s.sesErr("InvalidSNSDestination", "CreateConfigurationSetEventDestination", "ConfigurationSetName", "cs",
		"EventDestination.Name", "d", "EventDestination.SNSDestination.TopicARN", missing)
	assert.Equal(t, "SNS topic &lt;"+missing+"&gt; not found.", r.field("Message"))

	r = s.sesErr("ConfigurationSetDoesNotExist", "CreateConfigurationSetEventDestination",
		"ConfigurationSetName", "none", "EventDestination.Name", "d",
		"EventDestination.SNSDestination.TopicARN", topic)
	assert.Equal(t, "Configuration set &lt;none&gt; does not exist.", r.field("Message"))
	assert.Equal(t, []string{"Successfully validated SNS topic for Amazon SES event publishing."},
		s.receive(queue, 1))

	s.sesOK("CreateConfigurationSetEventDestination", "ConfigurationSetName", "cs", "EventDestination.Name", "d",
		"EventDestination.SNSDestination.TopicARN", topic)
	s.sesErr("EventDestinationAlreadyExists", "CreateConfigurationSetEventDestination", "ConfigurationSetName", "cs",
		"EventDestination.Name", "d", "EventDestination.SNSDestination.TopicARN", topic)
	s.sesErr("ConfigurationSetDoesNotExist", "DeleteConfigurationSetEventDestination",
		"ConfigurationSetName", "none", "EventDestinationName", "d")
}

// SNS delivers to email and email-json subscriptions, pending as they are,
// into the mailbox through SendEmail; and a send whose event destination's
// topic has an email subscription lands there too.
func Test_snsEmailSubscriptions_deliverToMailbox(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	topic := s.snsOK("CreateTopic", "Name", "mailing").field("TopicArn")

	s.snsOK("Subscribe", "TopicArn", topic, "Protocol", "email", "Endpoint", "plain@example.com")
	s.snsOK("Subscribe", "TopicArn", topic, "Protocol", "email-json", "Endpoint", "json@example.com")
	// Raw delivery on an email-json subscription sends the message as
	// published, as LocalStack's create_sns_message_body does.
	s.snsOK("Subscribe", "TopicArn", topic, "Protocol", "email-json", "Endpoint", "raw@example.com",
		"Attributes.entry.1.key", "RawMessageDelivery", "Attributes.entry.1.value", "true")
	s.snsOK("Publish", "TopicArn", topic, "Message", "hello subscribers")

	var box mailbox

	require.Eventually(t, func() bool {
		box, _ = s.mail("/_aws/ses?email=admin@localstack.com")

		return len(box.Messages) == 3
	}, waitFor, pollEvery)

	byRecipient := map[string]map[string]any{}

	for _, m := range box.Messages {
		dest, _ := m["Destination"].(map[string]any)
		to, _ := dest["ToAddresses"].([]any)
		require.Len(t, to, 1)

		address, _ := to[0].(string)
		byRecipient[address] = m

		assert.Equal(t, "SNS-Subscriber-Endpoint", m["Subject"])
	}

	plain, _ := byRecipient["plain@example.com"]["Body"].(map[string]any)
	assert.Equal(t, "hello subscribers", plain["text_part"])

	raw, _ := byRecipient["raw@example.com"]["Body"].(map[string]any)
	assert.Equal(t, "hello subscribers", raw["text_part"])

	jsonBody, _ := byRecipient["json@example.com"]["Body"].(map[string]any)
	text, _ := jsonBody["text_part"].(string)

	var envelope map[string]any
	require.NoError(t, json.Unmarshal([]byte(text), &envelope), text)
	assert.Equal(t, "Notification", envelope["Type"])
	assert.Equal(t, "hello subscribers", envelope["Message"])
	assert.Equal(t, topic, envelope["TopicArn"])
}

// Templates: LocalStack's and moto's checks, listing, and rendering.
func Test_templates(t *testing.T) {
	t.Parallel()

	s := newStack(t)

	s.sesOK("CreateTemplate", "Template.TemplateName", "t1", "Template.SubjectPart", "Hi {{name}}",
		"Template.TextPart", "{{#each items}}[{{n}}]{{/each}}{{#if vip}}VIP{{else}}std{{/if}}",
		"Template.HtmlPart", "<b>{{name}}</b>")
	s.sesErr("AlreadyExists", "CreateTemplate", "Template.TemplateName", "t1", "Template.SubjectPart", "x")
	s.sesErr("InvalidParameterValue", "CreateTemplate", "Template.TemplateName", "t2")
	s.sesErr("ValidationError", "CreateTemplate", "Template.SubjectPart", "x")

	assert.Equal(t, "t1", s.sesOK("ListTemplates").field("Name"))
	assert.Equal(t, "Hi {{name}}", s.sesOK("GetTemplate", "TemplateName", "t1").field("SubjectPart"))
	s.sesErr("TemplateDoesNotExist", "GetTemplate", "TemplateName", "none")

	rendered := s.sesOK("TestRenderTemplate", "TemplateName", "t1",
		"TemplateData", `{"name":"Ann","items":[{"n":1},{"n":"two"}],"vip":false}`).field("RenderedTemplate")
	rendered = unescape(rendered)
	assert.Contains(t, rendered, "Subject: Hi Ann\r\n")
	assert.Contains(t, rendered, "\n[1][two]std\n")
	assert.Contains(t, rendered, "\n<b>Ann</b>\n")

	r := s.sesErr("MissingRenderingAttribute", "TestRenderTemplate", "TemplateName", "t1",
		"TemplateData", `{"items":[]}`)
	assert.Equal(t, "Attribute 'name' is not present in the rendering data.", unescape(r.field("Message")))
	s.sesErr("InvalidRenderingParameter", "TestRenderTemplate", "TemplateName", "t1",
		"TemplateData", `not json`)

	// Blocks nested past the renderer's bound answer a 400, not a crash.
	s.sesOK("CreateTemplate", "Template.TemplateName", "deep", "Template.SubjectPart",
		strings.Repeat("{{#if a}}", 101)+"x"+strings.Repeat("{{/if}}", 101))
	s.sesErr("InvalidRenderingParameter", "TestRenderTemplate", "TemplateName", "deep", "TemplateData", `{"a":1}`)
	s.sesOK("DeleteTemplate", "TemplateName", "deep")

	s.sesOK("UpdateTemplate", "Template.TemplateName", "t1", "Template.SubjectPart", "new")
	assert.Equal(t, "new", s.sesOK("GetTemplate", "TemplateName", "t1").field("SubjectPart"))
	s.sesErr("TemplateDoesNotExist", "UpdateTemplate", "Template.TemplateName", "none", "Template.SubjectPart", "x")

	s.sesOK("DeleteTemplate", "TemplateName", "t1")
	s.sesOK("DeleteTemplate", "TemplateName", "t1")
	assert.Empty(t, s.sesOK("ListTemplates").field("Name"))

	s.sesOK("VerifyEmailIdentity", "EmailAddress", sender)
	s.sesErr("TemplateDoesNotExist", "SendTemplatedEmail", "Source", sender,
		"Destination.ToAddresses.member.1", recipient, "Template", "t1", "TemplateData", "{}")
}

// Identity settings: notification headers with LocalStack's checks, topics,
// forwarding, MAIL FROM and DKIM.
func Test_identitySettings(t *testing.T) {
	t.Parallel()

	s := newStack(t)

	r := s.sesErr("InvalidParameterValue", "SetIdentityHeadersInNotificationsEnabled", "Identity", sender,
		"NotificationType", "Other", "Enabled", "true")
	assert.Equal(t, "Invalid notification type: Other. Valid values are: Bounce, Complaint, Delivery.",
		r.field("Message"))

	r = s.sesErr("MessageRejected", "SetIdentityHeadersInNotificationsEnabled", "Identity", sender,
		"NotificationType", "Bounce", "Enabled", "true")
	assert.Equal(t, "Identity "+sender+" is not verified or does not exist.", r.field("Message"))

	s.sesOK("VerifyEmailAddress", "EmailAddress", "Sender Name <"+sender+">")
	s.sesOK("SetIdentityHeadersInNotificationsEnabled", "Identity", sender, "NotificationType", "Bounce",
		"Enabled", "true")
	s.sesOK("SetIdentityNotificationTopic", "Identity", sender, "NotificationType", "Delivery",
		"SnsTopic", "arn:aws:sns:us-east-1:000000000000:t")
	s.sesOK("SetIdentityFeedbackForwardingEnabled", "Identity", sender, "ForwardingEnabled", "false")

	attrs := s.sesOK("GetIdentityNotificationAttributes", "Identities.member.1", sender)
	assert.Equal(t, "true", attrs.field("HeadersInBounceNotificationsEnabled"))
	assert.Equal(t, "false", attrs.field("HeadersInComplaintNotificationsEnabled"))
	assert.Equal(t, "false", attrs.field("ForwardingEnabled"))
	assert.Equal(t, "arn:aws:sns:us-east-1:000000000000:t", attrs.field("DeliveryTopic"))

	verify := s.sesOK("GetIdentityVerificationAttributes", "Identities.member.1", "x@unknown.org",
		"Identities.member.2", "unknown.org")
	assert.Equal(t, 2, strings.Count(verify.body, "<VerificationStatus>Success</VerificationStatus>"))
	assert.Equal(t, 1, strings.Count(verify.body, "<VerificationToken>"))

	s.sesOK("VerifyDomainDkim", "Domain", "example.com")
	dkim := s.sesOK("GetIdentityDkimAttributes", "Identities.member.1", "example.com",
		"Identities.member.2", "else.org")
	assert.Equal(t, 3, strings.Count(dkim.body, "<member>"))
	assert.Contains(t, dkim.body, "<DkimVerificationStatus>NotStarted</DkimVerificationStatus>")

	s.sesErr("InvalidParameterValue", "SetIdentityMailFromDomain", "Identity", "nobody.org",
		"MailFromDomain", "mail.nobody.org")
	s.sesErr("InvalidParameterValue", "SetIdentityMailFromDomain", "Identity", "example.com",
		"MailFromDomain", "mail.other.org")
	s.sesOK("SetIdentityMailFromDomain", "Identity", "example.com", "MailFromDomain", "mail.example.com")
	mailFrom := s.sesOK("GetIdentityMailFromDomainAttributes", "Identities.member.1", "example.com")
	assert.Equal(t, "mail.example.com", mailFrom.field("MailFromDomain"))
	assert.Equal(t, "UseDefaultValue", mailFrom.field("BehaviorOnMXFailure"))

	s.sesOK("DeleteVerifiedEmailAddress", "EmailAddress", sender)
	assert.NotContains(t, s.sesOK("ListVerifiedEmailAddresses").body, sender)
}

// Receipt rule sets: create, clone with the rules in order, the active set and
// moto's name checks.
func Test_receiptRuleSets(t *testing.T) {
	t.Parallel()

	s := newStack(t)

	s.sesOK("CreateReceiptRuleSet", "RuleSetName", "orig")
	s.sesErr("AlreadyExists", "CreateReceiptRuleSet", "RuleSetName", "orig")
	s.sesErr("ValidationError", "CreateReceiptRuleSet", "RuleSetName", "-bad")
	s.sesErr("ValidationError", "CreateReceiptRuleSet", "RuleSetName", strings.Repeat("a", 65))

	s.sesOK("CreateReceiptRule", "RuleSetName", "orig", "Rule.Name", "r1", "Rule.Enabled", "true")
	s.sesOK("CreateReceiptRule", "RuleSetName", "orig", "After", "r1", "Rule.Name", "r2")
	s.sesOK("CreateReceiptRule", "RuleSetName", "orig", "Rule.Name", "r0")
	s.sesErr("RuleDoesNotExist", "CreateReceiptRule", "RuleSetName", "orig", "After", "none", "Rule.Name", "r3")
	s.sesErr("RuleSetDoesNotExist", "CreateReceiptRule", "RuleSetName", "none", "Rule.Name", "r3")

	s.sesOK("CloneReceiptRuleSet", "RuleSetName", "copy", "OriginalRuleSetName", "orig")

	described := s.sesOK("DescribeReceiptRuleSet", "RuleSetName", "copy")
	// The set's own Name comes first, in its Metadata.
	assert.Equal(t, []string{"copy", "r0", "r1", "r2"}, names(described.body))

	s.sesOK("SetActiveReceiptRuleSet", "RuleSetName", "copy")
	assert.Equal(t, "copy", s.sesOK("DescribeActiveReceiptRuleSet").field("Name"))
	s.sesErr("CannotDelete", "DeleteReceiptRuleSet", "RuleSetName", "copy")

	list := s.sesOK("ListReceiptRuleSets")
	assert.Equal(t, []string{"copy", "orig"}, names(list.body))

	s.sesOK("DeleteReceiptRuleSet", "RuleSetName", "orig")
	s.sesOK("DeleteReceiptRuleSet", "RuleSetName", "orig")
}

// names are the <Name> values of body, in order.
func names(body string) []string {
	matches := regexp.MustCompile(`<Name>([^<]*)</Name>`).FindAllStringSubmatch(body, -1)
	out := make([]string, 0, len(matches))

	for _, m := range matches {
		out = append(out, m[1])
	}

	return out
}

// unescape undoes the XML escapes of a field.
func unescape(s string) string {
	return strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&", "&#39;", "'", "&#34;", `"`,
		"&quot;", `"`, "&apos;", "'", "&#xA;", "\n", "&#xD;", "\r", "&#x9;", "\t").Replace(s)
}

func b64(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}
