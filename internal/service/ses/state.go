package ses

import (
	"slices"
	"strings"
	"sync"
	"time"

	api "github.com/kylecannon/gostack/internal/api/ses"
)

const (
	identityEmail  = "EmailAddress"
	identityDomain = "Domain"

	notificationBounce    = "Bounce"
	notificationComplaint = "Complaint"
	notificationDelivery  = "Delivery"
)

// notifications are an identity's feedback settings, moto's sns_topics entry
// with the header flags LocalStack keeps beside it. They are kept by the name
// the call gave, verified or not, as moto keeps them.
type notifications struct {
	// Topics are the SNS topics of the Bounce, Complaint and Delivery
	// notifications, by notification type.
	Topics map[string]string `json:"topics,omitempty"`
	// Forwarding is ForwardingEnabled, true until it is set.
	Forwarding *bool `json:"forwarding,omitzero"`
	// Headers is HeadersIn<type>NotificationsEnabled, by notification type.
	Headers map[string]bool `json:"headers,omitempty"`
}

// mailFrom is an identity's custom MAIL FROM domain.
type mailFrom struct {
	Domain    string `json:"domain"`
	MXFailure string `json:"mxFailure,omitempty"`
}

// template is an email template.
type template struct {
	Name    string    `json:"name"`
	Subject string    `json:"subject"`
	Text    string    `json:"text,omitempty"`
	HTML    string    `json:"html,omitempty"`
	Created time.Time `json:"created"`
}

// configSet is a configuration set and its event destinations, in the order
// they were added.
type configSet struct {
	Name         string                 `json:"name"`
	Destinations []api.EventDestination `json:"destinations,omitempty"`
	// Reputation is ReputationMetricsEnabled, nil until it is set.
	Reputation *bool `json:"reputation,omitzero"`
}

// destination returns the index of the event destination named name.
func (c *configSet) destination(name string) (int, bool) {
	i := slices.IndexFunc(c.Destinations, func(d api.EventDestination) bool { return deref(d.Name) == name })

	return i, i >= 0
}

// ruleSet is a receipt rule set and its rules, in their order.
type ruleSet struct {
	Name    string            `json:"name"`
	Created time.Time         `json:"created"`
	Rules   []api.ReceiptRule `json:"rules,omitempty"`
}

// rule returns the index of the rule named name.
func (r *ruleSet) rule(name string) (int, bool) {
	i := slices.IndexFunc(r.Rules, func(rule api.ReceiptRule) bool { return deref(rule.Name) == name })

	return i, i >= 0
}

// State is SES in one account and region. One lock covers it: every call
// holds it for a few map operations, and never while it calls another service.
type State struct {
	mu sync.RWMutex

	// identities maps each verified identity to its type, identityEmail or
	// identityDomain, and identityOrder is the order they were verified in.
	identities    map[string]string
	identityOrder []string
	notifications map[string]*notifications
	mailFrom      map[string]mailFrom
	// policies are the authorization policies of each identity, by name.
	policies map[string]map[string]string
	// dkim is the DkimEnabled an identity was set to; an identity not in it
	// has DKIM enabled.
	dkim map[string]bool
	// sendingPaused is set by UpdateAccountSendingEnabled(false).
	sendingPaused bool
	// filters are the IP address filters, in the order they were made.
	filters       []api.ReceiptFilter
	templates     map[string]*template
	templateOrder []string
	configSets    map[string]*configSet
	configOrder   []string
	ruleSets      map[string]*ruleSet
	// active is the name of the active receipt rule set, "" for none.
	active string
	// sent counts the recipients of every accepted send and rejected the
	// sends refused for an unverified source, as moto's sent_message_count and
	// rejected_messages_count.
	sent     int64
	rejected int64
}

func newState(_, _ string) *State {
	s := &State{}
	s.reset()

	return s
}

// reset empties s in place, under its lock, as store.Bundle's emptyFn.
func (s *State) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.clear()
}

// clear empties s. The caller holds s.mu for writing.
func (s *State) clear() {
	s.identities = map[string]string{}
	s.identityOrder = nil
	s.notifications = map[string]*notifications{}
	s.mailFrom = map[string]mailFrom{}
	s.policies = map[string]map[string]string{}
	s.dkim = map[string]bool{}
	s.sendingPaused = false
	s.filters = nil
	s.templates = map[string]*template{}
	s.templateOrder = nil
	s.configSets = map[string]*configSet{}
	s.configOrder = nil
	s.ruleSets = map[string]*ruleSet{}
	s.active = ""
	s.sent = 0
	s.rejected = 0
}

// addIdentity verifies name, of kind identityEmail or identityDomain, when it
// is not already. The caller holds s.mu for writing.
func (s *State) addIdentity(name, kind string) {
	if _, ok := s.identities[name]; ok {
		return
	}

	s.identities[name] = kind
	s.identityOrder = append(s.identityOrder, name)
}

// removeIdentity drops name. The caller holds s.mu for writing.
func (s *State) removeIdentity(name string) {
	if _, ok := s.identities[name]; !ok {
		return
	}

	delete(s.identities, name)
	delete(s.policies, name)
	delete(s.dkim, name)
	s.identityOrder = slices.DeleteFunc(s.identityOrder, func(n string) bool { return n == name })

	// What an address kept only because its domain was verified goes with it.
	for key := range s.policies {
		if !s.verified(key) {
			delete(s.policies, key)
		}
	}

	for key := range s.dkim {
		if !s.verified(key) {
			delete(s.dkim, key)
		}
	}
}

// verified reports whether address may send: moto's _is_verified_address, the
// address itself or its domain is a verified identity. The caller holds s.mu.
func (s *State) verified(address string) bool {
	address = parseAddress(address)
	if _, ok := s.identities[address]; ok {
		return true
	}

	_, domain, _ := strings.Cut(address, "@")
	if domain == "" {
		domain = address
	}

	_, ok := s.identities[domain]

	return ok
}

// notificationsOf returns the notification settings of name, adding them when
// there are none. The caller holds s.mu for writing.
func (s *State) notificationsOf(name string) *notifications {
	n, ok := s.notifications[name]
	if !ok {
		n = &notifications{}
		s.notifications[name] = n
	}

	return n
}

// removeTemplate drops the template named name. The caller holds s.mu for
// writing.
func (s *State) removeTemplate(name string) {
	if _, ok := s.templates[name]; !ok {
		return
	}

	delete(s.templates, name)
	s.templateOrder = slices.DeleteFunc(s.templateOrder, func(n string) bool { return n == name })
}

// removeConfigSet drops the configuration set named name. The caller holds
// s.mu for writing.
func (s *State) removeConfigSet(name string) {
	delete(s.configSets, name)
	s.configOrder = slices.DeleteFunc(s.configOrder, func(n string) bool { return n == name })
}
