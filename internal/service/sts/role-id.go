package sts

import (
	"bytes"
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

// The elements of IAM's GetRole answer roleID reads. The role's are the first
// of each name in it: no member before them, and none of the role's others,
// has either name.
var (
	roleIDOpen  = []byte("<RoleId>")
	roleIDClose = []byte("</RoleId>")
	arnOpen     = []byte("<Arn>")
	arnClose    = []byte("</Arn>")
)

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

	id, idFound := xmlElement(resp.Body, roleIDOpen, roleIDClose)
	arn, arnFound := xmlElement(resp.Body, arnOpen, arnClose)

	if !idFound || !arnFound || arn != roleArn || id == "" {
		return newRoleID()
	}

	return id
}

// xmlElement is the text of the first element of body that open and closeTag
// bound, decoded by encoding/xml so an escaped character reads as itself. Only
// that element is decoded: xml.Unmarshal of the whole answer, with its
// URL-encoded trust policy, was a sixth of an AssumeRole's CPU time.
func xmlElement(body, open, closeTag []byte) (string, bool) {
	start := bytes.Index(body, open)
	if start < 0 {
		return "", false
	}

	length := bytes.Index(body[start:], closeTag)
	if length < 0 {
		return "", false
	}

	var text string
	if xml.Unmarshal(body[start:start+length+len(closeTag)], &text) != nil {
		return "", false
	}

	return text, true
}
