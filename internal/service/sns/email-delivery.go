package sns

import (
	"log/slog"
	"net/url"

	"github.com/kylecannon/gostack/internal/account"
	"github.com/kylecannon/gostack/internal/inproc"
)

// Delivery to email and email-json subscriptions, LocalStack's
// EmailJsonTopicPublisher and EmailTopicPublisher: SNS verifies the endpoint
// and the sender with SES, then has SES send the message, which lands in SES's
// mailbox (/_aws/ses). The three calls are three deliveries on the endpoint's
// lane, so they run in order and a publish never waits for SES.

const (
	sesService     = "ses"
	sesVersion     = "2010-12-01"
	sesContentType = "application/x-www-form-urlencoded"
	sesVerify      = "VerifyEmailAddress"
	sesSend        = "SendEmail"
	// defaultSESSender is the sender when SNS_SES_SENDER_ADDRESS is not set,
	// LocalStack's.
	defaultSESSender = "admin@localstack.com"
	// emailSubject is the Subject of every email SNS sends.
	emailSubject = "SNS-Subscriber-Endpoint"
	// emailLanePrefix keeps an email lane apart from a queue's or an
	// endpoint's.
	emailLanePrefix = "email:"
)

// appendEmailDeliveries appends the deliveries of m to the email subscriber s:
// an email subscription gets the message as published, an email-json one the
// JSON a queue gets, or the message as published when it has raw delivery, as
// LocalStack's create_sns_message_body does. The calls go to the default
// account and region, where LocalStack's land: it reads them from the
// endpoint, which is no ARN.
func (p *Provider) appendEmailDeliveries(deliveries []delivery, s *subscriber, m *outgoing, version string) []delivery {
	body := m.content(s.protocol)

	if s.protocol == protocolEmailJSON && !s.raw {
		signed, err := p.envelopeFor(m, version, s.protocol)
		if err != nil {
			slog.Error("SNS delivery skipped: cannot sign the message", "subscription", s.arn, "error", err)

			return deliveries
		}

		body = string(signed.Body(s.arn))
	}

	sender := p.settings().SESSenderAddress
	if sender == "" {
		sender = defaultSESSender
	}

	lane := emailLanePrefix + s.endpoint

	return append(deliveries,
		delivery{sub: s.sub, call: sesCall(lane, sesVerify, url.Values{"EmailAddress": {s.endpoint}})},
		delivery{sub: s.sub, call: sesCall(lane, sesVerify, url.Values{"EmailAddress": {sender}})},
		delivery{sub: s.sub, call: sesCall(lane, sesSend, url.Values{
			"Source":                           {sender},
			"Destination.ToAddresses.member.1": {s.endpoint},
			"Message.Subject.Data":             {emailSubject},
			"Message.Body.Text.Data":           {body},
		})},
	)
}

// sesCall is the query call of the SES action on lane, with form.
func sesCall(lane, action string, form url.Values) inproc.Call {
	form.Set("Action", action)
	form.Set("Version", sesVersion)

	return inproc.Call{
		Account: account.Default, Region: account.DefaultRegion, Service: sesService, ContentType: sesContentType,
		Body: []byte(form.Encode()), Lane: lane,
	}
}
