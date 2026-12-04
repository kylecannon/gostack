package ses

import (
	"context"
	"slices"
	"strconv"
	"strings"

	api "github.com/kylecannon/gostack/internal/api/ses"
)

const (
	// domainVerificationToken is the token moto answers every
	// VerifyDomainIdentity with.
	domainVerificationToken = "QTKknzFg2J4ygwa+XvHAxUl1hyHoY0gVfZdfjIedHZ0=" //nolint:gosec // moto's token

	statusSuccess    = "Success"
	statusNotStarted = "NotStarted"

	// maxListItems is the most identities ListIdentities answers in a page.
	maxListItems = 1000

	mxUseDefault = "UseDefaultValue"
	mxReject     = "RejectMessage"
)

// dkimTokens are the three tokens moto answers for every domain.
var dkimTokens = []string{
	"vvjuipp74whm76gqoni7qmwwn4w4qusjiainivf6sf",
	"3frqe7jn4obpuxjpwpolz6ipb3k5nvt2nhjpik2oy",
	"wrqplteh7oodxnad7hsl4mixg2uavzneazxv5sxi2",
}

// verify adds an identity of kind under name in the call's place.
func (p *Provider) verify(ctx context.Context, name, kind string) error {
	c, err := p.callOf(ctx)
	if err != nil {
		return err
	}

	c.state.mu.Lock()
	c.state.addIdentity(name, kind)
	c.state.mu.Unlock()

	return nil
}

// VerifyEmailIdentity verifies an address at once: no mail is sent.
func (p *Provider) VerifyEmailIdentity(
	ctx context.Context, in *api.VerifyEmailIdentityInput,
) (*api.VerifyEmailIdentityOutput, error) {
	err := p.verify(ctx, parseAddress(deref(in.EmailAddress)), identityEmail)
	if err != nil {
		return nil, err
	}

	return &api.VerifyEmailIdentityOutput{}, nil
}

// VerifyEmailAddress is the older form of VerifyEmailIdentity.
func (p *Provider) VerifyEmailAddress(
	ctx context.Context, in *api.VerifyEmailAddressInput,
) (*api.VerifyEmailAddressOutput, error) {
	err := p.verify(ctx, parseAddress(deref(in.EmailAddress)), identityEmail)
	if err != nil {
		return nil, err
	}

	return &api.VerifyEmailAddressOutput{}, nil
}

// VerifyDomainIdentity verifies a domain, lowercased, at once.
func (p *Provider) VerifyDomainIdentity(
	ctx context.Context, in *api.VerifyDomainIdentityInput,
) (*api.VerifyDomainIdentityOutput, error) {
	err := p.verify(ctx, strings.ToLower(deref(in.Domain)), identityDomain)
	if err != nil {
		return nil, err
	}

	return &api.VerifyDomainIdentityOutput{VerificationToken: new(domainVerificationToken)}, nil
}

// VerifyDomainDkim verifies a domain, as moto does, and answers its fixed DKIM
// tokens.
func (p *Provider) VerifyDomainDkim(
	ctx context.Context, in *api.VerifyDomainDkimInput,
) (*api.VerifyDomainDkimOutput, error) {
	err := p.verify(ctx, strings.ToLower(deref(in.Domain)), identityDomain)
	if err != nil {
		return nil, err
	}

	return &api.VerifyDomainDkimOutput{DkimTokens: slices.Clone(dkimTokens)}, nil
}

// ListIdentities lists the identities in the order they were verified, of one
// type when IdentityType names one.
func (p *Provider) ListIdentities(ctx context.Context, in *api.ListIdentitiesInput) (*api.ListIdentitiesOutput, error) {
	kind := deref(in.IdentityType)
	if in.IdentityType != nil && kind != identityEmail && kind != identityDomain {
		return nil, validationError("Value '" + kind +
			"' at 'identityType' failed to satisfy constraint: Member must satisfy enum value set: [Domain, EmailAddress]")
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	limit := maxListItems

	if in.MaxItems != nil {
		limit = int(*in.MaxItems)
		if limit < 1 || limit > maxListItems {
			return nil, validationError("Value '" + strconv.Itoa(limit) + "' at 'maxItems' failed to satisfy constraint: " +
				"Member must have value less than or equal to 1000 and greater than or equal to 1")
		}
	}

	start := 0

	if in.NextToken != nil {
		n, err := strconv.Atoi(*in.NextToken)
		if err != nil || n < 0 {
			return nil, invalidParameter("Invalid next token: " + *in.NextToken)
		}

		start = n
	}

	all := c.state.identitiesOf(kind)
	start = min(start, len(all))
	end := min(start+limit, len(all))
	out := &api.ListIdentitiesOutput{Identities: all[start:end]}

	if end < len(all) {
		out.NextToken = new(strconv.Itoa(end))
	}

	return out, nil
}

// ListVerifiedEmailAddresses lists the verified addresses.
func (p *Provider) ListVerifiedEmailAddresses(
	ctx context.Context, _ *api.ListVerifiedEmailAddressesInput,
) (*api.ListVerifiedEmailAddressesOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	return &api.ListVerifiedEmailAddressesOutput{VerifiedEmailAddresses: c.state.identitiesOf(identityEmail)}, nil
}

// identitiesOf lists the identities of kind, or every one when kind is "".
func (s *State) identitiesOf(kind string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := []string{}

	for _, name := range s.identityOrder {
		if kind == "" || s.identities[name] == kind {
			out = append(out, name)
		}
	}

	return out
}

// DeleteIdentity removes an identity. One that does not exist is no error.
func (p *Provider) DeleteIdentity(ctx context.Context, in *api.DeleteIdentityInput) (*api.DeleteIdentityOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	c.state.removeIdentity(deref(in.Identity))
	c.state.mu.Unlock()

	return &api.DeleteIdentityOutput{}, nil
}

// DeleteVerifiedEmailAddress is the older form of DeleteIdentity.
func (p *Provider) DeleteVerifiedEmailAddress(
	ctx context.Context, in *api.DeleteVerifiedEmailAddressInput,
) (*api.DeleteVerifiedEmailAddressOutput, error) {
	_, err := p.DeleteIdentity(ctx, &api.DeleteIdentityInput{Identity: in.EmailAddress})
	if err != nil {
		return nil, err
	}

	return &api.DeleteVerifiedEmailAddressOutput{}, nil
}

// GetIdentityVerificationAttributes answers Success for every identity asked
// about, verified or not, and a fresh token for a domain, as LocalStack does.
func (*Provider) GetIdentityVerificationAttributes(
	_ context.Context, in *api.GetIdentityVerificationAttributesInput,
) (*api.GetIdentityVerificationAttributesOutput, error) {
	attrs := make(map[string]api.IdentityVerificationAttributes, len(in.Identities))

	for _, name := range in.Identities {
		a := api.IdentityVerificationAttributes{VerificationStatus: new(statusSuccess)}
		if !strings.Contains(name, "@") {
			a.VerificationToken = new(newUUID())
		}

		attrs[name] = a
	}

	return &api.GetIdentityVerificationAttributesOutput{VerificationAttributes: attrs}, nil
}

// GetIdentityNotificationAttributes answers the notification settings of each
// identity asked about: its topics, ForwardingEnabled (true until set) and the
// header flags (false until set).
func (p *Provider) GetIdentityNotificationAttributes(
	ctx context.Context, in *api.GetIdentityNotificationAttributesInput,
) (*api.GetIdentityNotificationAttributesOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := c.state

	s.mu.RLock()
	defer s.mu.RUnlock()

	attrs := make(map[string]api.IdentityNotificationAttributes, len(in.Identities))

	for _, name := range in.Identities {
		n := s.notifications[name]
		if n == nil {
			n = &notifications{}
		}

		a := api.IdentityNotificationAttributes{
			ForwardingEnabled:                      new(n.Forwarding == nil || *n.Forwarding),
			HeadersInBounceNotificationsEnabled:    new(n.Headers[notificationBounce]),
			HeadersInComplaintNotificationsEnabled: new(n.Headers[notificationComplaint]),
			HeadersInDeliveryNotificationsEnabled:  new(n.Headers[notificationDelivery]),
		}

		if topic, ok := n.Topics[notificationBounce]; ok {
			a.BounceTopic = new(topic)
		}

		if topic, ok := n.Topics[notificationComplaint]; ok {
			a.ComplaintTopic = new(topic)
		}

		if topic, ok := n.Topics[notificationDelivery]; ok {
			a.DeliveryTopic = new(topic)
		}

		attrs[name] = a
	}

	return &api.GetIdentityNotificationAttributesOutput{NotificationAttributes: attrs}, nil
}

// SetIdentityNotificationTopic sets or, with no SnsTopic, clears the topic of
// one notification type, any type kept as moto keeps it. SES publishes no feedback to it: no mail bounces,
// complains or is delivered here.
func (p *Provider) SetIdentityNotificationTopic(
	ctx context.Context, in *api.SetIdentityNotificationTopicInput,
) (*api.SetIdentityNotificationTopicOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	kind := deref(in.NotificationType)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	n := s.notificationsOf(deref(in.Identity))

	if in.SnsTopic == nil {
		delete(n.Topics, kind)

		return &api.SetIdentityNotificationTopicOutput{}, nil
	}

	if n.Topics == nil {
		n.Topics = map[string]string{}
	}

	n.Topics[kind] = *in.SnsTopic

	return &api.SetIdentityNotificationTopicOutput{}, nil
}

// SetIdentityFeedbackForwardingEnabled sets ForwardingEnabled.
func (p *Provider) SetIdentityFeedbackForwardingEnabled(
	ctx context.Context, in *api.SetIdentityFeedbackForwardingEnabledInput,
) (*api.SetIdentityFeedbackForwardingEnabledOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	c.state.notificationsOf(deref(in.Identity)).Forwarding = new(isTrue(in.ForwardingEnabled))
	c.state.mu.Unlock()

	return &api.SetIdentityFeedbackForwardingEnabledOutput{}, nil
}

// SetIdentityHeadersInNotificationsEnabled sets one header flag of a verified
// identity, with LocalStack's checks in its order: the notification type,
// then the identity.
func (p *Provider) SetIdentityHeadersInNotificationsEnabled(
	ctx context.Context, in *api.SetIdentityHeadersInNotificationsEnabledInput,
) (*api.SetIdentityHeadersInNotificationsEnabledOutput, error) {
	kind := deref(in.NotificationType)
	err := checkNotificationType(kind)
	if err != nil {
		return nil, err
	}

	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name := deref(in.Identity)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.identities[name]; !ok {
		return nil, api.NewMessageRejected("Identity " + name + " is not verified or does not exist.")
	}

	n := s.notificationsOf(name)
	if n.Headers == nil {
		n.Headers = map[string]bool{}
	}

	n.Headers[kind] = isTrue(in.Enabled)

	return &api.SetIdentityHeadersInNotificationsEnabledOutput{}, nil
}

// checkNotificationType refuses a notification type SES does not have.
func checkNotificationType(kind string) error {
	switch kind {
	case notificationBounce, notificationComplaint, notificationDelivery:
		return nil
	}

	return invalidParameter("Invalid notification type: " + kind +
		". Valid values are: Bounce, Complaint, Delivery.")
}

// SetIdentityMailFromDomain sets or, with no MailFromDomain, clears the custom
// MAIL FROM domain of a verified identity, with moto's checks.
func (p *Provider) SetIdentityMailFromDomain(
	ctx context.Context, in *api.SetIdentityMailFromDomainInput,
) (*api.SetIdentityMailFromDomainOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name := deref(in.Identity)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.verified(name) {
		return nil, invalidParameter("Identity '" + name + "' does not exist.")
	}

	if in.MailFromDomain == nil {
		delete(s.mailFrom, name)

		return &api.SetIdentityMailFromDomainOutput{}, nil
	}

	domain := *in.MailFromDomain
	parent := name[strings.LastIndexByte(name, '@')+1:]

	if !strings.HasSuffix(domain, parent) {
		return nil, invalidParameter("Provided MAIL-FROM domain '" + domain +
			"' is not subdomain of the domain of the identity '" + parent + "'.")
	}

	behavior := deref(in.BehaviorOnMXFailure)
	if in.BehaviorOnMXFailure != nil && behavior != mxReject && behavior != mxUseDefault {
		return nil, validationError("1 validation error detected: Value '" + behavior +
			"' at 'behaviorOnMXFailure'failed to satisfy constraint: Member must satisfy enum value set: " +
			"[RejectMessage, UseDefaultValue]")
	}

	s.mailFrom[name] = mailFrom{Domain: domain, MXFailure: behavior}

	return &api.SetIdentityMailFromDomainOutput{}, nil
}

// GetIdentityMailFromDomainAttributes answers the MAIL FROM settings of each
// verified identity asked about.
func (p *Provider) GetIdentityMailFromDomainAttributes(
	ctx context.Context, in *api.GetIdentityMailFromDomainAttributesInput,
) (*api.GetIdentityMailFromDomainAttributesOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := c.state

	s.mu.RLock()
	defer s.mu.RUnlock()

	attrs := map[string]api.IdentityMailFromDomainAttributes{}

	for _, name := range in.Identities {
		if _, ok := s.identities[name]; !ok {
			continue
		}

		m := s.mailFrom[name]
		a := api.IdentityMailFromDomainAttributes{BehaviorOnMXFailure: new(mxUseDefault)}

		if m.MXFailure != "" {
			a.BehaviorOnMXFailure = new(m.MXFailure)
		}

		if m.Domain != "" {
			a.MailFromDomain = new(m.Domain)
			a.MailFromDomainStatus = new(statusSuccess)
		}

		attrs[name] = a
	}

	return &api.GetIdentityMailFromDomainAttributesOutput{MailFromDomainAttributes: attrs}, nil
}

// GetIdentityDkimAttributes answers DKIM as enabled for every identity asked
// about: verified with moto's tokens for a verified domain, Success for a
// verified address, NotStarted for the rest.
func (p *Provider) GetIdentityDkimAttributes(
	ctx context.Context, in *api.GetIdentityDkimAttributesInput,
) (*api.GetIdentityDkimAttributesOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := c.state

	s.mu.RLock()
	defer s.mu.RUnlock()

	attrs := make(map[string]api.IdentityDkimAttributes, len(in.Identities))

	for _, name := range in.Identities {
		kind, ok := s.identities[name]
		enabled := true
		if v, set := s.dkim[name]; set {
			enabled = v
		}

		a := api.IdentityDkimAttributes{DkimEnabled: new(enabled), DkimVerificationStatus: new(statusNotStarted)}

		if ok {
			a.DkimVerificationStatus = new(statusSuccess)
		}

		if ok && kind == identityDomain {
			a.DkimTokens = slices.Clone(dkimTokens)
		}

		attrs[name] = a
	}

	return &api.GetIdentityDkimAttributesOutput{DkimAttributes: attrs}, nil
}
