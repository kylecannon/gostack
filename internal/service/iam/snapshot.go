package iam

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
)

// snapshotVersion is the version of the snapshot envelope: {"v":1,"data":...}.
// Restore refuses any other.
const snapshotVersion = 1

// snapshotOptions are the json settings of a snapshot, on both sides of it. A
// map is written in key order, so the same state gives the same bytes, and a
// string that is not valid UTF-8 goes through as it is.
var snapshotOptions = json.JoinOptions(
	json.Deterministic(true),
	jsontext.AllowInvalidUTF8(true),
)

var errSnapshot = errors.New("iam snapshot")

type snapshotFile struct {
	Version int          `json:"v"`
	Data    snapshotData `json:"data"`
}

type snapshotData struct {
	Accounts []accountData `json:"accounts"`
}

// accountData is one account: its roles and users by name and its policies by
// ARN. A user carries its access keys, secrets included.
type accountData struct {
	Account  string    `json:"account"`
	Roles    []*role   `json:"roles"`
	Policies []*policy `json:"policies"`
	Users    []*user   `json:"users,omitempty"`
}

// Snapshot writes every account's roles, policies and users to w as json. It
// implements persist.Snapshotter. Each State is copied under its own read
// lock, then encoded with no lock held.
func (p *Provider) Snapshot(w io.Writer) error {
	file := snapshotFile{Version: snapshotVersion, Data: snapshotData{Accounts: []accountData{}}}

	p.states.Range(func(accountID, _ string, s *State) bool {
		if saved := s.save(accountID); len(saved.Roles) > 0 || len(saved.Policies) > 0 || len(saved.Users) > 0 {
			file.Data.Accounts = append(file.Data.Accounts, saved)
		}

		return true
	})

	slices.SortFunc(file.Data.Accounts, func(a, b accountData) int { return strings.Compare(a.Account, b.Account) })

	err := json.MarshalEncode(jsontext.NewEncoder(w, snapshotOptions), &file, snapshotOptions)
	if err != nil {
		return fmt.Errorf("write iam snapshot: %w", err)
	}

	return nil
}

// save copies one State, roles and users by name and policies by ARN.
func (s *State) save(accountID string) accountData {
	s.mu.RLock()
	defer s.mu.RUnlock()

	saved := accountData{
		Account:  accountID,
		Roles:    make([]*role, 0, len(s.roles)),
		Policies: make([]*policy, 0, len(s.policies)),
		Users:    make([]*user, 0, len(s.users)),
	}

	for _, name := range slices.Sorted(maps.Keys(s.roles)) {
		r := *s.roles[name]
		r.Tags, r.Inline, r.Attached = slices.Clone(r.Tags), slices.Clone(r.Inline), slices.Clone(r.Attached)
		saved.Roles = append(saved.Roles, &r)
	}

	for _, arn := range slices.Sorted(maps.Keys(s.policies)) {
		pol := *s.policies[arn]
		pol.Tags, pol.Versions = slices.Clone(pol.Tags), slices.Clone(pol.Versions)
		saved.Policies = append(saved.Policies, &pol)
	}

	for _, name := range slices.Sorted(maps.Keys(s.users)) {
		u := *s.users[name]
		u.Tags, u.Keys = slices.Clone(u.Tags), slices.Clone(u.Keys)
		saved.Users = append(saved.Users, &u)
	}

	return saved
}

// Restore replaces every account's roles, policies and users with what r holds. It
// implements persist.Snapshotter. The snapshot is read and checked whole
// before anything changes; one that is not valid leaves IAM empty.
func (p *Provider) Restore(r io.Reader) error {
	built, err := readSnapshot(r)

	p.states.Reset("", "")

	if err != nil {
		return err
	}

	for _, b := range built {
		s := p.states.Get(b.account, stateRegion)
		s.mu.Lock()
		s.roles, s.policies, s.users, s.keys = b.roles, b.policies, b.users, b.keys
		s.mu.Unlock()
	}

	return nil
}

// builtState is a State read from a snapshot, before it is put in place.
type builtState struct {
	account  string
	roles    map[string]*role
	policies map[string]*policy
	users    map[string]*user
	keys     map[string]string
}

// readSnapshot decodes a snapshot and checks it.
func readSnapshot(r io.Reader) ([]builtState, error) {
	var file snapshotFile

	err := json.UnmarshalDecode(jsontext.NewDecoder(r, snapshotOptions), &file, snapshotOptions)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errSnapshot, err)
	}

	if file.Version != snapshotVersion {
		return nil, fmt.Errorf("%w: version %d is not %d", errSnapshot, file.Version, snapshotVersion)
	}

	built := make([]builtState, 0, len(file.Data.Accounts))
	seen := map[string]bool{}

	for i := range file.Data.Accounts {
		saved := &file.Data.Accounts[i]
		if seen[saved.Account] {
			return nil, fmt.Errorf("%w: account %q appears twice", errSnapshot, saved.Account)
		}

		seen[saved.Account] = true

		b, err := buildState(saved)
		if err != nil {
			return nil, fmt.Errorf("%w: account %q: %w", errSnapshot, saved.Account, err)
		}

		built = append(built, b)
	}

	return built, nil
}

// buildState checks one saved account: every role, policy and user named, none
// twice, every policy with its default version among at most five, every
// access key with an ID and a secret, held by one user only, and no user with
// more than two.
func buildState(saved *accountData) (builtState, error) {
	b := builtState{
		account:  saved.Account,
		roles:    make(map[string]*role, len(saved.Roles)),
		policies: make(map[string]*policy, len(saved.Policies)),
		users:    make(map[string]*user, len(saved.Users)),
		keys:     map[string]string{},
	}

	for _, r := range saved.Roles {
		if r == nil || r.Name == "" || b.roles[r.Name] != nil {
			return builtState{}, errors.New("a role has no name, or one that appears twice")
		}

		b.roles[r.Name] = r
	}

	for _, pol := range saved.Policies {
		switch {
		case pol == nil || pol.Arn == "" || b.policies[pol.Arn] != nil:
			return builtState{}, errors.New("a policy has no ARN, or one that appears twice")
		case len(pol.Versions) == 0 || len(pol.Versions) > maxPolicyVersions || pol.version(pol.DefaultVersion) < 0:
			return builtState{}, fmt.Errorf("policy %q has %d versions and default %q",
				pol.Arn, len(pol.Versions), pol.DefaultVersion)
		default:
		}

		pol.NextVersion = cmp.Or(pol.NextVersion, len(pol.Versions)+1)
		b.policies[pol.Arn] = pol
	}

	err := b.addUsers(saved.Users)
	if err != nil {
		return builtState{}, err
	}

	return b, nil
}

// addUsers checks the saved users and indexes their access keys.
func (b *builtState) addUsers(users []*user) error {
	for _, u := range users {
		if u == nil || u.Name == "" || b.users[u.Name] != nil {
			return errors.New("a user has no name, or one that appears twice")
		}

		if len(u.Keys) > maxAccessKeys {
			return fmt.Errorf("user %q has %d access keys", u.Name, len(u.Keys))
		}

		for _, key := range u.Keys {
			if key.ID == "" || key.Secret == "" {
				return fmt.Errorf("user %q has an access key with no ID or no secret", u.Name)
			}

			if _, taken := b.keys[key.ID]; taken {
				return fmt.Errorf("access key %q appears twice", key.ID)
			}

			b.keys[key.ID] = u.Name
		}

		b.users[u.Name] = u
	}

	return nil
}

// SnapshotVersion implements persist.Versioned: Load leaves a file of a later
// version where it is, and never gives it to Restore.
func (*Provider) SnapshotVersion() int {
	return snapshotVersion
}
