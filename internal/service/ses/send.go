package ses

import (
	"context"
	"regexp"
	"slices"
	"strings"

	api "github.com/kylecannon/gostack/internal/api/ses"
)

const (
	// recipientLimit is the most recipients one send may have, moto's
	// RECIPIENT_LIMIT.
	recipientLimit = 50
	// maxTagLength is the longest a tag's name or value may be.
	maxTagLength = 255
	// sesTagPrefix marks AWS's own tags, whose names skip the name check.
	sesTagPrefix = "ses:"
)

var (
	tagNamePattern  = regexp.MustCompile(`^[A-Za-z0-9_-]*$`)
	tagValuePattern = regexp.MustCompile(`^[A-Za-z0-9_\-.@]*$`)
)

// checkTags is LocalStack's check of SendEmail's tags, in its order.
func checkTags(tags []api.MessageTag) error {
	for _, t := range tags {
		name, value := deref(t.Name), deref(t.Value)

		switch {
		case name == "":
			return invalidParameter("The tag name must be specified.")
		case value == "":
			return invalidParameter("The tag value must be specified.")
		case len(name) > maxTagLength:
			return invalidParameter("Tag name cannot exceed 255 characters.")
		case !tagNamePattern.MatchString(strings.TrimPrefix(name, sesTagPrefix)):
			return invalidParameter("Invalid tag name <" + name +
				">: only alphanumeric ASCII characters, '_',  '-' are allowed.")
		case len(value) > maxTagLength:
			return invalidParameter("Tag value cannot exceed 255 characters.")
		case !tagValuePattern.MatchString(value):
			return invalidParameter("Invalid tag value <" + value +
				">: only alphanumeric ASCII characters, '_',  '-' , '.', '@' are allowed.")
		}
	}

	return nil
}

// recipientsOf is every address of d, To, then CC, then BCC.
func recipientsOf(d *api.Destination) []string {
	if d == nil {
		return nil
	}

	out := make([]string, 0, len(d.ToAddresses)+len(d.CcAddresses)+len(d.BccAddresses))
	out = append(out, d.ToAddresses...)
	out = append(out, d.CcAddresses...)

	return append(out, d.BccAddresses...)
}

// accepted is what a send that passed its checks takes out of the state: its
// message id and the event destinations of its configuration set.
type accepted struct {
	id           string
	destinations []api.EventDestination
}

// sendCheck is what accept checks of a send.
type sendCheck struct {
	source     string
	recipients []string
	// tooMany is the message of a send over the recipient limit.
	tooMany string
	// addresses checks that every address has a domain; moto skips it for a
	// bulk send.
	addresses bool
	// template, when it is not "", must name a template.
	template string
	// configSet names the configuration set whose event destinations the send
	// goes to.
	configSet string
}

// accept runs moto's checks of a send, in its order, and when they pass counts
// the recipients as sent.
func (c *call) accept(check sendCheck) (accepted, error) {
	if len(check.recipients) > recipientLimit {
		return accepted{}, api.NewMessageRejected(check.tooMany)
	}

	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.sendingPaused {
		return accepted{}, errSendingPaused()
	}

	if !s.verified(check.source) {
		s.rejected++

		return accepted{}, api.NewMessageRejected("Email address not verified " + check.source)
	}

	if check.addresses {
		err := checkAddresses(check.source, check.recipients)
		if err != nil {
			return accepted{}, err
		}
	}

	if check.template != "" {
		if _, ok := s.templates[check.template]; !ok {
			return accepted{}, api.NewTemplateDoesNotExistException("Template (" + check.template + ") does not exist")
		}
	}

	s.sent += int64(len(check.recipients))

	return accepted{id: messageID(), destinations: s.destinationsOf(check.configSet)}, nil
}

// destinationsOf copies the event destinations of the configuration set named
// name, nil when there is none. The caller holds s.mu.
func (s *State) destinationsOf(name string) []api.EventDestination {
	if name == "" {
		return nil
	}

	cs, ok := s.configSets[name]
	if !ok {
		return nil
	}

	return slices.Clone(cs.Destinations)
}

// checkAddresses refuses an address with no domain, moto's "Missing domain".
func checkAddresses(source string, recipients []string) error {
	for _, a := range append([]string{source}, recipients...) {
		if !validAddress(a) {
			return invalidParameter("Missing domain")
		}
	}

	return nil
}

const (
	// maxSendPerDay is the Max24HourSend moto answers.
	maxSendPerDay = 200

	tooManyRecipients   = "Too many recipients."
	tooManyDestinations = "Too many destinations."
)

// SendEmail accepts a message, publishes its events and keeps it in the
// mailbox.
func (p *Provider) SendEmail(ctx context.Context, in *api.SendEmailInput) (*api.SendEmailOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkTags(in.Tags)
	if err != nil {
		return nil, err
	}

	source := deref(in.Source)
	recipients := recipientsOf(in.Destination)

	ok, err := c.accept(sendCheck{
		source: source, recipients: recipients, tooMany: tooManyRecipients, addresses: true,
		configSet: deref(in.ConfigurationSetName),
	})
	if err != nil {
		return nil, err
	}

	p.notify(ctx, ok.destinations, c.event(ok.id, source, recipients, in.Tags, false))

	mail := &sentEmail{
		ID: ok.id, Region: c.region, Destination: destinationOf(in.Destination), Source: source,
		Timestamp: mailTime(p.now()),
	}
	mail.setMessage(in.Message)

	p.mailbox.add(ok.id, source, mail)

	return &api.SendEmailOutput{MessageId: &ok.id}, nil
}

// SendTemplatedEmail accepts a message made from a template, publishes its
// events and keeps it in the mailbox, unrendered, as LocalStack keeps it.
func (p *Provider) SendTemplatedEmail(
	ctx context.Context, in *api.SendTemplatedEmailInput,
) (*api.SendTemplatedEmailOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	source, template := deref(in.Source), deref(in.Template)
	recipients := recipientsOf(in.Destination)

	ok, err := c.accept(sendCheck{
		source: source, recipients: recipients, tooMany: tooManyRecipients, addresses: true, template: template,
		configSet: deref(in.ConfigurationSetName),
	})
	if err != nil {
		return nil, err
	}

	p.notify(ctx, ok.destinations, c.event(ok.id, source, recipients, in.Tags, true))

	p.mailbox.add(ok.id, source, &sentTemplated{
		ID: ok.id, Region: c.region, Source: source, Template: template, TemplateData: deref(in.TemplateData),
		Destination: destinationOf(in.Destination), Timestamp: mailTime(p.now()),
	})

	return &api.SendTemplatedEmailOutput{MessageId: &ok.id}, nil
}

// SendBulkTemplatedEmail accepts one message per destination. As in moto, it
// answers a message id for each and keeps nothing in the mailbox.
func (p *Provider) SendBulkTemplatedEmail(
	ctx context.Context, in *api.SendBulkTemplatedEmailInput,
) (*api.SendBulkTemplatedEmailOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	if len(in.Destinations) > recipientLimit {
		return nil, api.NewMessageRejected(tooManyDestinations)
	}

	var recipients []string
	for i := range in.Destinations {
		recipients = append(recipients, recipientsOf(in.Destinations[i].Destination)...)
	}

	_, err = c.accept(sendCheck{
		source: deref(in.Source), recipients: recipients, tooMany: tooManyDestinations, template: deref(in.Template),
	})
	if err != nil {
		return nil, err
	}

	status := make([]api.BulkEmailDestinationStatus, len(in.Destinations))
	for i := range status {
		status[i] = api.BulkEmailDestinationStatus{MessageId: new(messageID())}
	}

	return &api.SendBulkTemplatedEmailOutput{Status: status}, nil
}

// SendRawEmail accepts a message given whole. The sender, when the call names
// none, is read from the message's From line; the recipients are the call's
// Destinations followed by the message's To, CC and BCC addresses.
func (p *Provider) SendRawEmail(ctx context.Context, in *api.SendRawEmailInput) (*api.SendRawEmailOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	var raw string
	if in.RawMessage != nil {
		raw = string(in.RawMessage.Data)
	}

	source := deref(in.Source)
	if strings.TrimSpace(source) == "" {
		source = rawSource(raw)
		if source == "" {
			return nil, api.NewMessageRejected("")
		}
	}

	ok, err := c.acceptRaw(source, raw, in.Destinations, deref(in.ConfigurationSetName))
	if err != nil {
		return nil, err
	}

	p.notify(ctx, ok.destinations, c.event(ok.id, source, ok.recipients, in.Tags, false))

	p.mailbox.add(ok.id, source, &sentRaw{
		ID: ok.id, Region: c.region, Source: source, RawData: raw, Timestamp: mailTime(p.now()),
	})

	return &api.SendRawEmailOutput{MessageId: &ok.id}, nil
}

// acceptedRaw is an accepted raw send and its recipients.
type acceptedRaw struct {
	accepted

	recipients []string
}

// acceptRaw runs moto's send_raw_email checks.
func (c *call) acceptRaw(source, raw string, given []string, configSet string) (acceptedRaw, error) {
	address := parseAddress(source)
	recipients := append(slices.Clone(given), rawRecipients(raw)...)

	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.sendingPaused {
		return acceptedRaw{}, errSendingPaused()
	}

	if !s.verified(address) {
		return acceptedRaw{}, api.NewMessageRejected("Did not have authority to send from email " + address)
	}

	if len(recipients) > recipientLimit {
		return acceptedRaw{}, api.NewMessageRejected(tooManyRecipients)
	}

	err := checkAddresses(source, recipients)
	if err != nil {
		return acceptedRaw{}, err
	}

	s.sent += int64(len(recipients))

	return acceptedRaw{
		id: messageID(), destinations: s.destinationsOf(configSet), recipients: recipients,
	}, nil
}

// event is the event payload of a send made in c.
func (c *call) event(id, source string, recipients []string, tags []api.MessageTag, templated bool) *sendEvent {
	return &sendEvent{
		account: c.account, region: c.region, partition: c.partition,
		messageID: id, source: source, recipients: recipients, tags: tags, templated: templated,
	}
}

// GetSendQuota answers moto's fixed quota and the recipients sent so far.
func (p *Provider) GetSendQuota(ctx context.Context, _ *api.GetSendQuotaInput) (*api.GetSendQuotaOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.RLock()
	sent := float64(c.state.sent)
	c.state.mu.RUnlock()

	return &api.GetSendQuotaOutput{
		Max24HourSend: new(float64(maxSendPerDay)), MaxSendRate: new(1.0), SentLast24Hours: &sent,
	}, nil
}

// GetSendStatistics answers one data point: the recipients sent and the sends
// rejected so far.
func (p *Provider) GetSendStatistics(
	ctx context.Context, _ *api.GetSendStatisticsInput,
) (*api.GetSendStatisticsOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.RLock()
	sent, rejected := c.state.sent, c.state.rejected
	c.state.mu.RUnlock()

	return &api.GetSendStatisticsOutput{SendDataPoints: []api.SendDataPoint{{
		Timestamp: timeOf(p.now()), DeliveryAttempts: &sent, Rejects: &rejected,
		Complaints: new(int64(0)), Bounces: new(int64(0)),
	}}}, nil
}
