package ses

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	api "github.com/kylecannon/gostack/internal/api/ses"
)

// snapshotVersion is the version of the snapshot envelope: {"v":1,"data":...}.
// Restore refuses any other.
const snapshotVersion = 1

// snapshotOptions are the json settings of a snapshot, on both sides of it. A
// map is written in key order, so the same state gives the same bytes, and a
// string that is not valid UTF-8 is written with each invalid byte as U+FFFD,
// so a restore reads back the replaced text.
var snapshotOptions = json.JoinOptions(
	json.Deterministic(true),
	jsontext.AllowInvalidUTF8(true),
)

var errSnapshot = errors.New("ses snapshot")

// The mailbox is not in the snapshot: LocalStack's EMAILS is not part of the
// state its persistence saves, so a restart empties it there too.

type snapshotFile struct {
	Version int          `json:"v"`
	Data    snapshotData `json:"data"`
}

type snapshotData struct {
	States []stateData `json:"states"`
}

// stateData is one account and region, each list in the order it was made.
type stateData struct {
	Account       string                       `json:"account"`
	Region        string                       `json:"region"`
	Identities    []identityData               `json:"identities,omitempty"`
	Notifications map[string]*notifications    `json:"notifications,omitempty"`
	MailFrom      map[string]mailFrom          `json:"mailFrom,omitempty"`
	Policies      map[string]map[string]string `json:"policies,omitempty"`
	Dkim          map[string]bool              `json:"dkim,omitempty"`
	SendingPaused bool                         `json:"sendingPaused,omitzero"`
	Filters       []api.ReceiptFilter          `json:"filters,omitempty"`
	Templates     []*template                  `json:"templates,omitempty"`
	ConfigSets    []*configSet                 `json:"configSets,omitempty"`
	RuleSets      []*ruleSet                   `json:"ruleSets,omitempty"`
	Active        string                       `json:"active,omitempty"`
	Sent          int64                        `json:"sent,omitempty"`
	Rejected      int64                        `json:"rejected,omitempty"`
}

type identityData struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// empty reports whether d holds nothing to keep.
func (d *stateData) empty() bool {
	return len(d.Identities) == 0 && len(d.Notifications) == 0 && len(d.MailFrom) == 0 &&
		len(d.Policies) == 0 && len(d.Dkim) == 0 && !d.SendingPaused && len(d.Filters) == 0 &&
		len(d.Templates) == 0 && len(d.ConfigSets) == 0 && len(d.RuleSets) == 0 && d.Sent == 0 && d.Rejected == 0
}

// Snapshot writes the state of every account and region to w as json. It
// implements persist.Snapshotter. Each State is copied under its own read
// lock, then encoded with no lock held.
func (p *Provider) Snapshot(w io.Writer) error {
	file := snapshotFile{Version: snapshotVersion, Data: snapshotData{States: []stateData{}}}

	p.states.Range(func(account, region string, s *State) bool {
		if saved := s.save(account, region); !saved.empty() {
			file.Data.States = append(file.Data.States, saved)
		}

		return true
	})

	slices.SortFunc(file.Data.States, func(a, b stateData) int {
		return cmp.Or(strings.Compare(a.Account, b.Account), strings.Compare(a.Region, b.Region))
	})

	err := json.MarshalEncode(jsontext.NewEncoder(w, snapshotOptions), &file, snapshotOptions)
	if err != nil {
		return fmt.Errorf("write ses snapshot: %w", err)
	}

	return nil
}

// save copies one State. A kept event destination or rule is never changed in
// place, only replaced, so the lists are copied and their elements shared.
func (s *State) save(account, region string) stateData {
	s.mu.RLock()
	defer s.mu.RUnlock()

	saved := stateData{
		Account: account, Region: region, MailFrom: maps.Clone(s.mailFrom), Active: s.active,
		Dkim: maps.Clone(s.dkim), SendingPaused: s.sendingPaused, Filters: slices.Clone(s.filters),
		Sent: s.sent, Rejected: s.rejected,
	}

	for _, name := range s.identityOrder {
		saved.Identities = append(saved.Identities, identityData{Name: name, Type: s.identities[name]})
	}

	if len(s.notifications) > 0 {
		saved.Notifications = make(map[string]*notifications, len(s.notifications))

		for name, n := range s.notifications {
			saved.Notifications[name] = &notifications{
				Topics: maps.Clone(n.Topics), Forwarding: n.Forwarding, Headers: maps.Clone(n.Headers),
			}
		}
	}

	if len(s.policies) > 0 {
		saved.Policies = make(map[string]map[string]string, len(s.policies))

		for name, set := range s.policies {
			saved.Policies[name] = maps.Clone(set)
		}
	}

	for _, name := range s.templateOrder {
		t := *s.templates[name]
		saved.Templates = append(saved.Templates, &t)
	}

	for _, name := range s.configOrder {
		cs := *s.configSets[name]
		cs.Destinations = slices.Clone(cs.Destinations)
		saved.ConfigSets = append(saved.ConfigSets, &cs)
	}

	for _, set := range s.ruleSets {
		one := *set
		one.Rules = slices.Clone(set.Rules)
		saved.RuleSets = append(saved.RuleSets, &one)
	}

	slices.SortFunc(saved.RuleSets, func(a, b *ruleSet) int { return strings.Compare(a.Name, b.Name) })

	return saved
}

// Restore replaces the state of every account and region with what r holds. It
// implements persist.Snapshotter. The snapshot is read and checked whole before
// anything changes; one that is not valid leaves SES empty. The mailbox is
// left as it is.
func (p *Provider) Restore(r io.Reader) error {
	built, err := readSnapshot(r)

	p.states.Reset("", "")

	if err != nil {
		return err
	}

	for _, b := range built {
		s := p.states.Get(b.account, b.region)
		s.mu.Lock()
		s.identities, s.identityOrder = b.identities, b.identityOrder
		s.notifications, s.mailFrom = b.notifications, b.mailFrom
		s.policies, s.dkim, s.sendingPaused, s.filters = b.policies, b.dkim, b.sendingPaused, b.filters
		s.templates, s.templateOrder = b.templates, b.templateOrder
		s.configSets, s.configOrder = b.configSets, b.configOrder
		s.ruleSets, s.active = b.ruleSets, b.active
		s.sent, s.rejected = b.sent, b.rejected
		s.mu.Unlock()
	}

	return nil
}

// addIdentities adds the identities of a snapshot, each once and of a known
// type.
func (b *builtState) addIdentities(ids []identityData) error {
	for _, id := range ids {
		if _, ok := b.identities[id.Name]; ok || (id.Type != identityEmail && id.Type != identityDomain) {
			return fmt.Errorf("identity %q appears twice or has type %q", id.Name, id.Type)
		}

		b.identities[id.Name] = id.Type
		b.identityOrder = append(b.identityOrder, id.Name)
	}

	return nil
}

// addExtras adds the notifications, MAIL FROM domains, identity policies, DKIM settings and receipt filters of a
// snapshot, each filter once.
func (b *builtState) addExtras(saved *stateData) error {
	for name, n := range saved.Notifications {
		if n == nil {
			return fmt.Errorf("identity %q has null notifications", name)
		}

		b.notifications[name] = n
	}

	maps.Copy(b.mailFrom, saved.MailFrom)
	maps.Copy(b.dkim, saved.Dkim)

	for name, set := range saved.Policies {
		b.policies[name] = maps.Clone(set)
	}

	for i, f := range saved.Filters {
		if slices.ContainsFunc(saved.Filters[:i], func(o api.ReceiptFilter) bool { return deref(o.Name) == deref(f.Name) }) {
			return errors.New("a receipt filter appears twice")
		}
	}

	b.filters = slices.Clone(saved.Filters)

	return nil
}

// builtState is a State read from a snapshot, before it is put in place. Its
// lock is never used.
type builtState struct {
	account, region string

	identities    map[string]string
	identityOrder []string
	notifications map[string]*notifications
	mailFrom      map[string]mailFrom
	policies      map[string]map[string]string
	dkim          map[string]bool
	sendingPaused bool
	filters       []api.ReceiptFilter
	templates     map[string]*template
	templateOrder []string
	configSets    map[string]*configSet
	configOrder   []string
	ruleSets      map[string]*ruleSet
	active        string
	sent          int64
	rejected      int64
}

// readSnapshot decodes a snapshot and checks it, and builds the States it holds.
func readSnapshot(r io.Reader) ([]*builtState, error) {
	var file snapshotFile

	err := json.UnmarshalDecode(jsontext.NewDecoder(r, snapshotOptions), &file, snapshotOptions)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSnapshot, err)
	}

	if file.Version != snapshotVersion {
		return nil, fmt.Errorf("%w: version %d is not %d", errSnapshot, file.Version, snapshotVersion)
	}

	places := map[[2]string]bool{}
	built := make([]*builtState, 0, len(file.Data.States))

	for i := range file.Data.States {
		saved := &file.Data.States[i]

		place := [2]string{saved.Account, saved.Region}
		if places[place] {
			return nil, fmt.Errorf("%w: account %q region %q appears twice", errSnapshot, saved.Account, saved.Region)
		}

		places[place] = true

		one, err := buildState(saved)
		if err != nil {
			return nil, fmt.Errorf("%w: account %q region %q: %w", errSnapshot, saved.Account, saved.Region, err)
		}

		built = append(built, one)
	}

	return built, nil
}

// buildState checks one saved State and builds it: every name once, every
// identity of a known type, the counters not negative and the active rule set
// one that exists.
func buildState(saved *stateData) (*builtState, error) {
	b := &builtState{
		account: saved.Account, region: saved.Region,
		identities: make(map[string]string, len(saved.Identities)), notifications: map[string]*notifications{},
		mailFrom: map[string]mailFrom{}, templates: make(map[string]*template, len(saved.Templates)),
		configSets: make(map[string]*configSet, len(saved.ConfigSets)),
		ruleSets:   make(map[string]*ruleSet, len(saved.RuleSets)),
		policies:   map[string]map[string]string{}, dkim: map[string]bool{},
		sendingPaused: saved.SendingPaused,
		active:        saved.Active, sent: saved.Sent, rejected: saved.Rejected,
	}

	if saved.Sent < 0 || saved.Rejected < 0 {
		return nil, errors.New("a counter is negative")
	}

	err := b.addIdentities(saved.Identities)
	if err != nil {
		return nil, err
	}

	err = b.addExtras(saved)
	if err != nil {
		return nil, err
	}

	for _, t := range saved.Templates {
		if t == nil || t.Name == "" || b.templates[t.Name] != nil {
			return nil, errors.New("a template has no name, or one that appears twice")
		}

		b.templates[t.Name] = t
		b.templateOrder = append(b.templateOrder, t.Name)
	}

	for _, cs := range saved.ConfigSets {
		if cs == nil || b.configSets[cs.Name] != nil {
			return nil, errors.New("a configuration set is null or appears twice")
		}

		b.configSets[cs.Name] = cs
		b.configOrder = append(b.configOrder, cs.Name)
	}

	for _, set := range saved.RuleSets {
		if set == nil || set.Name == "" || b.ruleSets[set.Name] != nil {
			return nil, errors.New("a rule set has no name, or one that appears twice")
		}

		b.ruleSets[set.Name] = set
	}

	if b.active != "" && b.ruleSets[b.active] == nil {
		return nil, fmt.Errorf("the active rule set %q does not exist", b.active)
	}

	return b, nil
}

// SnapshotVersion implements persist.Versioned: Load leaves a file of a later
// version where it is, and never gives it to Restore.
func (*Provider) SnapshotVersion() int {
	return snapshotVersion
}
