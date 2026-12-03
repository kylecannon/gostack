package sts

import (
	"context"
	"encoding/xml"
	"net/url"

	"github.com/kylecannon/gostack/internal/inproc"
)

const (
	iamService     = "iam"
	iamRegion      = "us-east-1"
	iamVersion     = "2010-05-08"
	iamContentType = "application/x-www-form-urlencoded; charset=utf-8"
)

// getRoleResult is the part of IAM's GetRole answer roleID reads.
type getRoleResult struct {
	Arn    string `xml:"GetRoleResult>Role>Arn"`
	RoleID string `xml:"GetRoleResult>Role>RoleId"`
}

// roleID is the RoleId the session of an assumed role is named after: moto's
// AssumedRole.user_id. IAM is asked for the role named roleName in roleAccount
// with an in-process GetRole, and its RoleId is used when the role's ARN is
// roleArn, path and all, as moto's get_role_by_arn matches. A role IAM does not
// hold, an IAM that is not bound or not enabled, or any other answer gets a new
// random ID.
func (p *Provider) roleID(ctx context.Context, roleAccount, roleArn, roleName string) string {
	form := url.Values{"Action": {"GetRole"}, "Version": {iamVersion}, "RoleName": {roleName}}

	resp, err := p.client.Do(ctx, inproc.Call{
		Account: roleAccount, Region: iamRegion, Service: iamService, ContentType: iamContentType,
		Body: []byte(form.Encode()),
	})
	if err != nil || !resp.OK() {
		return newRoleID()
	}

	var got getRoleResult

	err = xml.Unmarshal(resp.Body, &got)
	if err != nil || got.Arn != roleArn || got.RoleID == "" {
		return newRoleID()
	}

	return got.RoleID
}
