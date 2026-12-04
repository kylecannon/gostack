package sts

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"github.com/kylecannon/gostack/internal/account"
	api "github.com/kylecannon/gostack/internal/api/sts"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/request"
)

const (
	partition = "aws"

	// defaultUserID is the UserId moto gives a caller that is not a session.
	defaultUserID = "AKIAIOSFODNN7EXAMPLE" //nolint:gosec // moto's documentation example, not a credential.

	// arnFields is the number of fields of an ARN.
	arnFields = 6
)

var (
	// roleARNPattern is LocalStack's check of a RoleArn. It lets
	// "arn:a:a:::aaaaaaaaaa" through, as LocalStack does.
	roleARNPattern = regexp.MustCompile(`^arn:[^:]+:[^:]+:[^:]*:[^:]*:[^:]+$`)
	// sessionNamePattern is the pattern AWS names in its error for a RoleSessionName
	// and a federated user Name. AWS's \w is the ASCII class, so "José" and a
	// full-width digit fail it.
	sessionNamePattern = regexp.MustCompile(`^[A-Za-z0-9_+=,.@-]*$`)
	accountPattern     = regexp.MustCompile(`^[0-9]{12}$`)
)

// GetCallerIdentity answers for the credentials of the call: the identity an
// STS call issued them for, the IAM user whose access key they are, or the root
// of the account the access key stands for.
func (p *Provider) GetCallerIdentity(
	ctx context.Context, _ *api.GetCallerIdentityInput,
) (*api.GetCallerIdentityOutput, error) {
	rc, err := callContext(ctx)
	if err != nil {
		return nil, err
	}

	key := accessKeyOf(rc)

	if found, ok := p.sessionOf(rc, key); ok {
		return &api.GetCallerIdentityOutput{
			UserId:  &found.userID,
			Account: &found.account,
			Arn:     &found.arn,
		}, nil
	}

	if p.users != nil && hasPrefix(key, account.PrefixLocalUser, account.PrefixUser) {
		if userID, arn, found := p.users(rc.AccountID, key); found {
			return &api.GetCallerIdentityOutput{UserId: &userID, Account: &rc.AccountID, Arn: &arn}, nil
		}
	}

	return &api.GetCallerIdentityOutput{
		UserId:  new(defaultUserID),
		Account: &rc.AccountID,
		Arn:     new("arn:" + partition + ":iam::" + rc.AccountID + ":root"),
	}, nil
}

// AssumeRole issues credentials for a role. The role need not exist.
func (p *Provider) AssumeRole(ctx context.Context, in *api.AssumeRoleInput) (*api.AssumeRoleOutput, error) {
	rc, err := callContext(ctx)
	if err != nil {
		return nil, err
	}

	invalid := validateAssumeRole(in)
	if invalid != nil {
		return nil, invalid
	}

	tags, conflict := p.sessionTags(rc, in)
	if conflict != nil {
		return nil, conflict
	}

	creds, user := p.assume(ctx, rc, *in.RoleArn, *in.RoleSessionName, in.DurationSeconds, tags)

	return &api.AssumeRoleOutput{Credentials: creds, AssumedRoleUser: user, SourceIdentity: in.SourceIdentity}, nil
}

// AssumeRoleWithWebIdentity issues credentials for a role without looking at
// the token.
func (p *Provider) AssumeRoleWithWebIdentity(
	ctx context.Context, in *api.AssumeRoleWithWebIdentityInput,
) (*api.AssumeRoleWithWebIdentityOutput, error) {
	rc, err := callContext(ctx)
	if err != nil {
		return nil, err
	}

	if in.RoleArn == nil {
		return nil, nullMember("roleArn")
	}

	if in.RoleSessionName == nil {
		return nil, nullMember("roleSessionName")
	}

	var limits violations

	limits.roleARN(in.RoleArn)
	limits.name("roleSessionName", in.RoleSessionName, maxSessionNameLength)
	limits.duration(in.DurationSeconds, maxRoleDurationSeconds)

	invalid := limits.err()
	if invalid != nil {
		return nil, invalid
	}

	creds, user := p.assume(ctx, rc, *in.RoleArn, *in.RoleSessionName, in.DurationSeconds, nil)

	return &api.AssumeRoleWithWebIdentityOutput{
		Credentials:     creds,
		AssumedRoleUser: user,
		Provider:        in.ProviderId,
	}, nil
}

// AssumeRoleWithSAML issues credentials for a role. The session name comes from
// the assertion, as it does on AWS; the assertion's signature is not checked.
func (p *Provider) AssumeRoleWithSAML(
	ctx context.Context, in *api.AssumeRoleWithSAMLInput,
) (*api.AssumeRoleWithSAMLOutput, error) {
	rc, err := callContext(ctx)
	if err != nil {
		return nil, err
	}

	if in.RoleArn == nil {
		return nil, nullMember("roleArn")
	}

	if in.SAMLAssertion == nil {
		return nil, nullMember("sAMLAssertion")
	}

	var limits violations

	limits.roleARN(in.RoleArn)
	limits.samlAssertion(in.SAMLAssertion)
	limits.duration(in.DurationSeconds, maxRoleDurationSeconds)

	invalid := limits.err()
	if invalid != nil {
		return nil, invalid
	}

	parsed, rejected := parseAssertion(*in.SAMLAssertion)
	if rejected != nil {
		return nil, rejected
	}

	creds, user := p.assume(ctx, rc, *in.RoleArn, parsed.sessionName, in.DurationSeconds, nil)

	return &api.AssumeRoleWithSAMLOutput{
		Credentials:     creds,
		AssumedRoleUser: user,
		Subject:         new(parsed.subject),
		SubjectType:     new(parsed.subjectType),
		Issuer:          new(parsed.issuer),
		Audience:        new(parsed.audience),
	}, nil
}

// GetAccessKeyInfo returns the account an access key ID belongs to, whichever
// account the caller is. The ID is decoded the way every call's account is, so a
// key that carries no account answers the default one. LocalStack answers the
// caller's account.
func (p *Provider) GetAccessKeyInfo(
	_ context.Context, in *api.GetAccessKeyInfoInput,
) (*api.GetAccessKeyInfoOutput, error) {
	if in.AccessKeyId == nil {
		return nil, nullMember("accessKeyId")
	}

	var limits violations

	limits.accessKeyID(in.AccessKeyId)

	invalid := limits.err()
	if invalid != nil {
		return nil, invalid
	}

	return &api.GetAccessKeyInfoOutput{Account: new(account.FromAccessKey(*in.AccessKeyId, p.parity()))}, nil
}

// GetFederationToken issues credentials for a federated user of the caller's
// account.
func (p *Provider) GetFederationToken(
	ctx context.Context, in *api.GetFederationTokenInput,
) (*api.GetFederationTokenOutput, error) {
	rc, err := callContext(ctx)
	if err != nil {
		return nil, err
	}

	if in.Name == nil {
		return nil, nullMember("name")
	}

	var limits violations

	limits.name("name", in.Name, maxUserNameLength)
	limits.duration(in.DurationSeconds, maxTokenDurationSeconds)

	invalid := limits.err()
	if invalid != nil {
		return nil, invalid
	}

	creds := p.newCredentials(rc.AccountID, in.DurationSeconds, defaultTokenDuration)
	user := &api.FederatedUser{
		FederatedUserId: new(rc.AccountID + ":" + *in.Name),
		Arn:             new("arn:" + partition + ":sts::" + rc.AccountID + ":federated-user/" + *in.Name),
	}

	p.remember(rc.AccountID, creds, session{userID: *user.FederatedUserId, account: rc.AccountID, arn: *user.Arn})

	return &api.GetFederationTokenOutput{Credentials: creds, FederatedUser: user}, nil
}

// GetSessionToken issues credentials that act as the caller: they carry the
// caller's account, and GetCallerIdentity with them answers as it does for the
// caller.
func (p *Provider) GetSessionToken(
	ctx context.Context, in *api.GetSessionTokenInput,
) (*api.GetSessionTokenOutput, error) {
	rc, err := callContext(ctx)
	if err != nil {
		return nil, err
	}

	var limits violations

	limits.duration(in.DurationSeconds, maxTokenDurationSeconds)

	invalid := limits.err()
	if invalid != nil {
		return nil, invalid
	}

	creds := p.newCredentials(rc.AccountID, in.DurationSeconds, defaultTokenDuration)

	return &api.GetSessionTokenOutput{Credentials: creds}, nil
}

// assume issues credentials for roleArn in the account the ARN names, or the
// caller's when it names none, and remembers who they stand for, the session
// tags they carry and their secret. The session is named after the role's
// RoleId in IAM (roleID).
func (p *Provider) assume(
	ctx context.Context, rc *request.Context, roleArn, sessionName string, duration *int32, tags []sessionTag,
) (*api.Credentials, *api.AssumedRoleUser) {
	arnPartition, roleAccount, roleName := splitRoleARN(roleArn)
	if !accountPattern.MatchString(roleAccount) {
		roleAccount = rc.AccountID
	}

	creds := p.newCredentials(roleAccount, duration, defaultAssumeDuration)
	user := &api.AssumedRoleUser{
		AssumedRoleId: new(p.roleID(ctx, roleAccount, roleArn, roleName) + ":" + sessionName),
		Arn: new("arn:" + arnPartition + ":sts::" + roleAccount + ":assumed-role/" +
			roleName + "/" + sessionName),
	}

	p.remember(roleAccount, creds, session{
		userID: *user.AssumedRoleId, account: roleAccount, arn: *user.Arn, tags: tags,
		secret: *creds.SecretAccessKey,
	})

	return creds, user
}

// remember stores who creds stand for, under the account their access key
// decodes to.
func (p *Provider) remember(accountID string, creds *api.Credentials, v session) {
	v.expires = creds.Expiration.Time
	p.sessions.Get(accountID, sessionRegion).put(*creds.AccessKeyId, v, p.now())
}

// sessionOf returns the identity of an access key ID the call's account issued.
func (p *Provider) sessionOf(rc *request.Context, accessKeyID string) (session, bool) {
	return p.sessions.Get(rc.AccountID, sessionRegion).get(accessKeyID, p.now())
}

// splitRoleARN returns the partition, the account and the role name of a role
// ARN. A part the ARN lacks is empty, except the partition, which defaults.
func splitRoleARN(roleArn string) (string, string, string) {
	arnPartition, roleAccount, resource := partition, "", roleArn

	if parts := strings.SplitN(roleArn, ":", arnFields); len(parts) == arnFields {
		arnPartition, roleAccount, resource = parts[1], parts[4], parts[5]
	}

	return arnPartition, roleAccount, resource[strings.LastIndexByte(resource, '/')+1:]
}

func validateAssumeRole(in *api.AssumeRoleInput) *awserr.Error {
	if in.RoleArn == nil {
		return nullMember("roleArn")
	}

	if in.RoleSessionName == nil {
		return nullMember("roleSessionName")
	}

	var limits violations

	limits.roleARN(in.RoleArn)
	limits.name("roleSessionName", in.RoleSessionName, maxSessionNameLength)
	limits.duration(in.DurationSeconds, maxRoleDurationSeconds)
	limits.tags(in.Tags)
	limits.transitiveKeys(in.TransitiveTagKeys)

	invalid := limits.err()
	if invalid != nil {
		return invalid
	}

	if !roleARNPattern.MatchString(*in.RoleArn) {
		return validationError(*in.RoleArn + " is invalid")
	}

	return nil
}

func nullMember(name string) *awserr.Error {
	return validationError("1 validation error detected: Value null at '" + name +
		"' failed to satisfy constraint: Member must not be null")
}

func validationError(message string) *awserr.Error {
	return senderError("ValidationError", message)
}

func invalidParameter(message string) *awserr.Error {
	return senderError("InvalidParameterValue", message)
}

func senderError(code, message string) *awserr.Error {
	return &awserr.Error{Code: code, Message: message, StatusCode: http.StatusBadRequest, Fault: awserr.FaultSender}
}

// callContext returns the request context the gateway attached.
func callContext(ctx context.Context) (*request.Context, *awserr.Error) {
	rc, ok := request.From(ctx)
	if !ok {
		return nil, awserr.Internal("the call has no request context")
	}

	return rc, nil
}

// accessKeyOf returns the access key ID the call was signed with.
func accessKeyOf(rc *request.Context) string {
	if rc.Request == nil {
		return ""
	}

	cred, _ := account.FromRequest(rc.Request)

	return cred.AccessKey
}
