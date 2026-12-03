package iam

import (
	"context"
	"crypto/rand"
	"strconv"
	"time"

	"github.com/kylecannon/gostack/internal/account"
	api "github.com/kylecannon/gostack/internal/api/iam"
	"github.com/kylecannon/gostack/internal/protocol"
)

const (
	userIDPrefix = "AIDA"
	userIDLength = 17

	// maxAccessKeys is how many access keys a user may have, AWS's quota and
	// moto's LIMIT_KEYS_PER_USER.
	maxAccessKeys = 2
	// secretKeyLength is the length of a secret access key.
	secretKeyLength = 40
	// secretAlphabet is moto's random_alphanumeric alphabet. It has 64
	// characters, so a random byte maps onto it with no bias.
	secretAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	secretMask     = 63

	keyActive = "Active"
)

// user is one IAM user. Its fields change only under the State's lock.
type user struct {
	ID                  string      `json:"id"`
	Name                string      `json:"name"`
	Path                string      `json:"path"`
	Arn                 string      `json:"arn"`
	PermissionsBoundary string      `json:"permissionsBoundary,omitempty"`
	Created             time.Time   `json:"created"`
	Tags                []tag       `json:"tags,omitempty"`
	Keys                []accessKey `json:"keys,omitempty"`
}

// accessKey is one access key of a user. The snapshot holds its secret in
// plaintext, as moto's state does.
type accessKey struct {
	ID      string    `json:"id"`
	Secret  string    `json:"secret"`
	Status  string    `json:"status"`
	Created time.Time `json:"created"`
}

// key returns the index of the access key id, or -1.
func (u *user) key(id string) int {
	for i := range u.Keys {
		if u.Keys[i].ID == id {
			return i
		}
	}

	return -1
}

// view is u in the API's shape. The caller holds the lock.
func (u *user) view() *api.User {
	out := &api.User{
		Path:       new(u.Path),
		UserName:   new(u.Name),
		UserId:     new(u.ID),
		Arn:        new(u.Arn),
		CreateDate: &protocol.Time{Time: u.Created},
		Tags:       apiTags(u.Tags),
	}

	if u.PermissionsBoundary != "" {
		out.PermissionsBoundary = &api.AttachedPermissionsBoundary{
			PermissionsBoundaryType: new(permissionsBoundaryType),
			PermissionsBoundaryArn:  new(u.PermissionsBoundary),
		}
	}

	return out
}

// user returns the user named name. The caller holds the lock.
func (s *State) user(name string) (*user, error) {
	u, found := s.users[name]
	if !found {
		return nil, noSuchUser(name)
	}

	return u, nil
}

func noSuchUser(name string) error {
	return api.NewNoSuchEntityException("The user with name " + name + " cannot be found.")
}

func noSuchKey(id string) error {
	return api.NewNoSuchEntityException("The Access Key with id " + id + " cannot be found")
}

// CreateUser stores a user. Nothing it is given is enforced.
func (p *Provider) CreateUser(ctx context.Context, in *api.CreateUserInput) (*api.CreateUserOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	tags, err := checkTags(in.Tags)
	if err != nil {
		return nil, err
	}

	name, userPath := deref(in.UserName), path(in.Path)
	u := &user{
		ID:                  userIDPrefix + rand.Text()[:userIDLength],
		Name:                name,
		Path:                userPath,
		Arn:                 c.arn("user", userPath, name),
		PermissionsBoundary: deref(in.PermissionsBoundary),
		Created:             c.now,
		Tags:                tags,
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	if _, found := c.state.users[name]; found {
		return nil, api.NewEntityAlreadyExistsException("User " + name + " already exists")
	}

	c.state.users[name] = u

	return &api.CreateUserOutput{User: u.view()}, nil
}

// DeleteUser removes a user. A user that still has access keys is refused, as
// AWS documents for DeleteUser; moto deletes it and leaves its keys behind.
func (p *Provider) DeleteUser(ctx context.Context, in *api.DeleteUserInput) (*api.DeleteUserOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	u, err := c.state.user(deref(in.UserName))
	if err != nil {
		return nil, err
	}

	if len(u.Keys) > 0 {
		return nil, api.NewDeleteConflictException("Cannot delete entity, must delete access keys first.")
	}

	delete(c.state.users, u.Name)

	return &api.DeleteUserOutput{}, nil
}

// CreateAccessKey issues an access key for a user. Its ID carries the account,
// so a call signed with it reaches the gateway as that account, with the prefix
// PARITY_AWS_ACCESS_KEY_ID picks, as LocalStack's patch of moto's AccessKey.
func (p *Provider) CreateAccessKey(
	ctx context.Context, in *api.CreateAccessKeyInput,
) (*api.CreateAccessKeyOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	prefix := account.PrefixLocalUser
	if p.parity() {
		prefix = account.PrefixUser
	}

	key := accessKey{
		ID:      account.NewAccessKeyID(c.account, prefix),
		Secret:  newSecret(),
		Status:  keyActive,
		Created: c.now,
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	u, err := c.state.user(deref(in.UserName))
	if err != nil {
		return nil, err
	}

	if len(u.Keys) >= maxAccessKeys {
		return nil, api.NewLimitExceededException(
			"Cannot exceed quota for AccessKeysPerUser: " + strconv.Itoa(maxAccessKeys))
	}

	u.Keys = append(u.Keys, key)
	c.state.keys[key.ID] = u.Name

	return &api.CreateAccessKeyOutput{AccessKey: &api.AccessKey{
		UserName:        new(u.Name),
		AccessKeyId:     new(key.ID),
		Status:          new(key.Status),
		SecretAccessKey: new(key.Secret),
		CreateDate:      &protocol.Time{Time: key.Created},
	}}, nil
}

// DeleteAccessKey removes an access key, of the user named or, when none is,
// of whichever user of the account has it.
func (p *Provider) DeleteAccessKey(
	ctx context.Context, in *api.DeleteAccessKeyInput,
) (*api.DeleteAccessKeyOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	id := deref(in.AccessKeyId)

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	name, found := c.state.keys[id]
	if in.UserName != nil {
		_, err = c.state.user(*in.UserName)
		if err != nil {
			return nil, err
		}

		found = found && name == *in.UserName
	}

	if !found {
		return nil, noSuchKey(id)
	}

	u := c.state.users[name]
	i := u.key(id)
	u.Keys = append(u.Keys[:i:i], u.Keys[i+1:]...)
	delete(c.state.keys, id)

	return &api.DeleteAccessKeyOutput{}, nil
}

// newSecret returns a secret access key of 40 characters.
func newSecret() string {
	raw := make([]byte, secretKeyLength)
	_, _ = rand.Read(raw) // crypto/rand.Read never returns an error.

	for i, b := range raw {
		raw[i] = secretAlphabet[b&secretMask]
	}

	return string(raw)
}

// hasUserKeyPrefix reports whether an access key ID can be a user's: long
// enough to carry an account, with an LKIA or AKIA prefix.
func hasUserKeyPrefix(accessKeyID string) bool {
	if len(accessKeyID) < accessKeyIDLength {
		return false
	}

	prefix := accessKeyID[:len(account.PrefixUser)]

	return prefix == account.PrefixLocalUser || prefix == account.PrefixUser
}

// accessKeyIDLength is the length of an access key ID that carries an account.
const accessKeyIDLength = 20

// keyOwner returns the user that owns the access key id in accountID, and the
// key, with the State's read lock held while fn runs.
func (p *Provider) keyOwner(accountID, id string, fn func(u *user, key *accessKey)) bool {
	if !hasUserKeyPrefix(id) {
		return false
	}

	s := p.states.Get(accountID, stateRegion)

	s.mu.RLock()
	defer s.mu.RUnlock()

	name, found := s.keys[id]
	if !found {
		return false
	}

	u := s.users[name]
	fn(u, &u.Keys[u.key(id)])

	return true
}

// UserOfAccessKey returns the UserId and ARN of the user of accountID that
// owns the access key id: what moto's get_caller_identity answers for a
// user's key. STS calls it; it is wired in cmd/gostack, since no IAM operation
// returns the owner of a key without 501 operations behind it.
func (p *Provider) UserOfAccessKey(accountID, id string) (userID, arn string, found bool) {
	found = p.keyOwner(accountID, id, func(u *user, _ *accessKey) { userID, arn = u.ID, u.Arn })

	return userID, arn, found
}

// SecretOf returns the secret of a user's access key, found in the account its
// ID decodes to. S3 checks a URL the key presigned with it, as LocalStack's S3
// reads the secret from moto's IAM. No IAM operation returns a secret after
// CreateAccessKey, so it is wired in cmd/gostack rather than called through the
// gateway.
func (p *Provider) SecretOf(id string) (secret string, found bool) {
	found = p.keyOwner(account.FromAccessKey(id, p.parity()), id, func(_ *user, key *accessKey) { secret = key.Secret })

	return secret, found
}
