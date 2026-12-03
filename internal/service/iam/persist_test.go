package iam_test

import (
	"bytes"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service/iam"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const iamName = "iam"

// startEngine loads IAM from dir through an engine that writes format, and
// returns the engine and a client of the loaded provider.
func startEngine(t *testing.T, dir string, format persist.Format) (*persist.Engine, *client) {
	t.Helper()

	return startEngineWith(t, dir, format, iam.New(nil))
}

// startEngineWith is startEngine with p as the provider loaded.
func startEngineWith(t *testing.T, dir string, format persist.Format, p *iam.Provider) (*persist.Engine, *client) {
	t.Helper()

	eng := persist.New(persist.Config{
		PersistVarSet: true, BaseDir: dir, Frequency: time.Hour, Formats: []persist.Format{format},
		MountDetector: func(string) bool { return false },
	})

	eng.Register(iamName, p.Registration().Persist)
	require.NoError(t, eng.Load(t.Context()))

	return eng, clientWith(t, p, eng)
}

// TestPersistedIAMSurvivesARestart writes roles and a policy in two accounts,
// flushes in each PERSIST_FORMAT, and loads them into a new provider.
func TestPersistedIAMSurvivesARestart(t *testing.T) {
	for format, file := range map[persist.Format]string{
		persist.FormatJSON: "store.json", persist.FormatBinary: "store.bin",
	} {
		t.Run(string(format), func(t *testing.T) {
			dir := t.TempDir()
			eng, c := startEngine(t, dir, format)

			role := c.createRole("exec", "Tags.member.1.Key", "k", "Tags.member.1.Value", "v")
			c.ok("PutRolePolicy", roleParam, "exec", policyParam, inlineName, docParam, permissions)
			pol := c.createPolicy("p")
			c.ok("CreatePolicyVersion", arnParam, pol.Arn, docParam, permissions, "SetAsDefault", "true")
			c.ok("AttachRolePolicy", roleParam, "exec", arnParam, pol.Arn)
			other := c.as(otherAccount).createRole("theirs")

			require.NoError(t, eng.Flush(t.Context()))

			_, err := os.Stat(filepath.Join(dir, iamName, file))
			require.NoError(t, err, "the state is written as %s", file)

			_, r := startEngine(t, dir, format)

			got := decode[getRoleResult](t, r.ok("GetRole", roleParam, "exec")).Role
			assert.Equal(t, role.RoleID, got.RoleID)
			assert.Equal(t, role.Arn, got.Arn)
			assert.Equal(t, []xmlTag{{Key: "k", Value: "v"}}, got.Tags)

			inline := decode[struct {
				Document string `xml:"GetRolePolicyResult>PolicyDocument"`
			}](t, r.ok("GetRolePolicy", roleParam, "exec", policyParam, inlineName))
			assert.JSONEq(t, permissions, unescape(t, inline.Document))

			restored := decode[getPolicyResult](t, r.ok("GetPolicy", arnParam, pol.Arn)).Policy
			assert.Equal(t, "v2", restored.DefaultVersionID)
			assert.Equal(t, 1, restored.AttachmentCount)

			version := decode[struct {
				ID string `xml:"CreatePolicyVersionResult>PolicyVersion>VersionId"`
			}](t, r.ok("CreatePolicyVersion", arnParam, pol.Arn, docParam, permissions))
			assert.Equal(t, "v3", version.ID, "the next version ID survives too")

			assert.Equal(t, other.Arn,
				decode[getRoleResult](t, r.as(otherAccount).ok("GetRole", roleParam, "theirs")).Role.Arn)
		})
	}
}

// TestPersistedAccessKeysSurviveARestart checks a user and its access key are
// saved, secret and all, and that the restored key is found by the lookups
// STS and S3 are wired to.
func TestPersistedAccessKeysSurviveARestart(t *testing.T) {
	dir := t.TempDir()
	eng, c := startEngine(t, dir, persist.FormatJSON)

	user := decode[createUserResult](t, c.as(userAccount).ok("CreateUser", userParam, "dev")).User
	key := decode[createAccessKeyResult](t, c.as(userAccount).ok("CreateAccessKey", userParam, "dev")).Key

	require.NoError(t, eng.Flush(t.Context()))

	p := iam.New(nil)
	_, r := startEngineWith(t, dir, persist.FormatJSON, p)

	secret, found := p.SecretOf(key.AccessKeyID)
	require.True(t, found)
	assert.Equal(t, key.SecretAccessKey, secret)

	userID, arn, found := p.UserOfAccessKey(userAccount, key.AccessKeyID)
	require.True(t, found)
	assert.Equal(t, user.UserID, userID)
	assert.Equal(t, user.Arn, arn)

	r.as(userAccount).fails(http.StatusConflict, codeDeleteConflict, "DeleteUser", userParam, "dev")
	r.as(userAccount).ok("DeleteAccessKey", keyIDParam, key.AccessKeyID)
	r.as(userAccount).ok("DeleteUser", userParam, "dev")
}

// TestSnapshotIsDeterministic checks the same state writes the same bytes.
func TestSnapshotIsDeterministic(t *testing.T) {
	p := iam.New(nil)
	c := clientWith(t, p, nil)

	for _, name := range []string{"c", "a", "b"} {
		c.createRole(name)
		c.createPolicy(name)
	}

	var first, second bytes.Buffer
	require.NoError(t, p.Snapshot(&first))
	require.NoError(t, p.Snapshot(&second))
	assert.Equal(t, first.String(), second.String())
}

// TestRestoreRefusesABadSnapshot checks a snapshot that is not valid is
// refused whole and leaves IAM empty.
func TestRestoreRefusesABadSnapshot(t *testing.T) {
	tests := []struct {
		name     string
		snapshot string
	}{
		{name: "not json", snapshot: "{"},
		{name: "another version", snapshot: `{"v":2,"data":{"accounts":[]}}`},
		{name: "an account twice", snapshot: `{"v":1,"data":{"accounts":[{"account":"1"},{"account":"1"}]}}`},
		{
			name:     "a role twice",
			snapshot: `{"v":1,"data":{"accounts":[{"account":"1","roles":[{"name":"r"},{"name":"r"}]}]}}`,
		},
		{
			name:     "a policy with no version",
			snapshot: `{"v":1,"data":{"accounts":[{"account":"1","policies":[{"arn":"a"}]}]}}`,
		},
		{
			name:     "a user twice",
			snapshot: `{"v":1,"data":{"accounts":[{"account":"1","users":[{"name":"u"},{"name":"u"}]}]}}`,
		},
		{
			name: "an access key held twice",
			snapshot: `{"v":1,"data":{"accounts":[{"account":"1","users":[` +
				`{"name":"a","keys":[{"id":"K","secret":"s"}]},{"name":"b","keys":[{"id":"K","secret":"s"}]}]}]}}`,
		},
		{
			name:     "an access key with no secret",
			snapshot: `{"v":1,"data":{"accounts":[{"account":"1","users":[{"name":"a","keys":[{"id":"K"}]}]}]}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := iam.New(nil)
			c := clientWith(t, p, nil)
			c.createRole("before")

			require.Error(t, p.Restore(strings.NewReader(tt.snapshot)))
			c.fails(http.StatusNotFound, codeNoSuchEntity, "GetRole", roleParam, "before")
		})
	}
}

// marks counts MarkDirty calls.
type marks struct {
	mu sync.Mutex
	n  int
}

func (m *marks) MarkDirty(string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.n++
}

func (m *marks) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.n
}

// TestOnlyChangesMarkIAMDirty checks a read leaves the state clean and a
// change marks it.
func TestOnlyChangesMarkIAMDirty(t *testing.T) {
	m := &marks{}
	c := clientWith(t, iam.New(nil), m)

	c.createRole("r")
	require.Equal(t, 1, m.count())

	c.ok("GetRole", roleParam, "r")
	c.ok(opListRoles)
	c.ok("ListRolePolicies", roleParam, "r")
	assert.Equal(t, 1, m.count(), "reads mark nothing")

	c.ok("TagRole", roleParam, "r", "Tags.member.1.Key", "k", "Tags.member.1.Value", "v")
	c.ok("DeleteRole", roleParam, "r")
	assert.Equal(t, 3, m.count())
}

// TestConcurrentChangesAndSnapshots runs role and policy changes from several
// goroutines while snapshots are taken, for the race detector. Each account's
// State has one lock and no call holds two, so there is no lock order to get
// wrong; this checks every path takes it.
func TestConcurrentChangesAndSnapshots(t *testing.T) {
	p := iam.New(nil)
	h := handlerFor(t, p, nil)
	c := clientWith(t, p, nil)
	pol := c.createPolicy("shared")

	const workers = 8

	var wg sync.WaitGroup

	done := make(chan struct{})

	wg.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				assert.NoError(t, p.Snapshot(io.Discard))
			}
		}
	})

	var changes sync.WaitGroup

	for worker := range workers {
		changes.Go(func() {
			w := newSink()
			role := url.Values{roleParam: {"r" + strconv.Itoa(worker)}}
			steps := []struct {
				action string
				params url.Values
			}{
				{"CreateRole", url.Values{trustParam: {trustPolicy}}},
				{opPutRolePolicy, url.Values{policyParam: {inlineName}, docParam: {permissions}}},
				{"AttachRolePolicy", url.Values{arnParam: {pol.Arn}}},
				{"TagRole", url.Values{"Tags.member.1.Key": {"k"}, "Tags.member.1.Value": {"v"}}},
				{opListRoles, url.Values{}},
				{"DetachRolePolicy", url.Values{arnParam: {pol.Arn}}},
				{"DeleteRolePolicy", url.Values{policyParam: {inlineName}}},
				{"DeleteRole", url.Values{}},
			}

			for range 20 {
				for _, step := range steps {
					params := maps.Clone(step.params)
					if step.action != opListRoles {
						maps.Copy(params, role)
					}

					assert.NoError(t, send(h, w, step.action, form(step.action, params)))
				}
			}
		})
	}

	changes.Wait()
	close(done)
	wg.Wait()

	assert.Equal(t, 0, decode[getPolicyResult](t, c.ok("GetPolicy", arnParam, pol.Arn)).Policy.AttachmentCount)
}
