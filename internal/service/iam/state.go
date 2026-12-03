package iam

import (
	"strings"
	"sync"
	"time"
)

// tag is a key and value on a role or a policy.
type tag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// inlinePolicy is a policy embedded in a role (PutRolePolicy).
type inlinePolicy struct {
	Name     string `json:"name"`
	Document string `json:"document"`
}

// attachment is a managed policy attached to a role. It keeps the policy's
// name and path, so a role still lists, and can detach, a policy that was
// deleted while attached, as LocalStack allows.
type attachment struct {
	Arn  string `json:"arn"`
	Name string `json:"name"`
	Path string `json:"path"`
}

// role is one IAM role. Its fields change only under the State's lock.
type role struct {
	ID                       string         `json:"id"`
	Name                     string         `json:"name"`
	Path                     string         `json:"path"`
	Arn                      string         `json:"arn"`
	AssumeRolePolicyDocument string         `json:"assumeRolePolicyDocument"`
	Description              string         `json:"description,omitempty"`
	MaxSessionDuration       int32          `json:"maxSessionDuration"`
	PermissionsBoundary      string         `json:"permissionsBoundary,omitempty"`
	Created                  time.Time      `json:"created"`
	Tags                     []tag          `json:"tags,omitempty"`
	Inline                   []inlinePolicy `json:"inline,omitempty"`
	Attached                 []attachment   `json:"attached,omitempty"`
}

// inline returns the index of the inline policy named name, or -1.
func (r *role) inline(name string) int {
	for i := range r.Inline {
		if r.Inline[i].Name == name {
			return i
		}
	}

	return -1
}

// attached returns the index of the attachment of the policy arn, or -1.
func (r *role) attached(arn string) int {
	for i := range r.Attached {
		if r.Attached[i].Arn == arn {
			return i
		}
	}

	return -1
}

// policyVersion is one version of a managed policy's document.
type policyVersion struct {
	ID       string    `json:"id"`
	Document string    `json:"document"`
	Created  time.Time `json:"created"`
}

// policy is one customer managed policy. Its fields change only under the
// State's lock.
type policy struct {
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	Path           string          `json:"path"`
	Arn            string          `json:"arn"`
	Description    string          `json:"description,omitempty"`
	Created        time.Time       `json:"created"`
	Updated        time.Time       `json:"updated"`
	DefaultVersion string          `json:"defaultVersion"`
	NextVersion    int             `json:"nextVersion"`
	Versions       []policyVersion `json:"versions"`
	Attachments    int             `json:"attachments"`
	Tags           []tag           `json:"tags,omitempty"`
}

// version returns the index of the version id, or -1.
func (p *policy) version(id string) int {
	for i := range p.Versions {
		if p.Versions[i].ID == id {
			return i
		}
	}

	return -1
}

// State is the IAM of one account. One lock covers it: a call holds it for a
// map lookup and a few slice operations, and reads share it.
type State struct {
	mu sync.RWMutex
	// roles holds each role under its name.
	roles map[string]*role
	// policies holds each customer managed policy under its ARN.
	policies map[string]*policy
	// users holds each user under its name.
	users map[string]*user
	// keys holds the name of the user that owns each access key, by key ID.
	keys map[string]string
}

func newState(string, string) *State {
	return &State{
		roles: map[string]*role{}, policies: map[string]*policy{}, users: map[string]*user{}, keys: map[string]string{},
	}
}

// reset empties the State in place.
func (s *State) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.roles = map[string]*role{}
	s.policies = map[string]*policy{}
	s.users = map[string]*user{}
	s.keys = map[string]string{}
}

// awsPolicyAccount follows the partition in the ARN of every AWS managed
// policy: arn:aws:iam::aws:policy/...
const awsPolicyAccount = ":iam::aws:policy/"

// isAWSManaged reports whether arn names an AWS managed policy.
func isAWSManaged(arn string) bool {
	return strings.Contains(arn, awsPolicyAccount)
}
