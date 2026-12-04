package ses_test

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const policyDoc = `{"Version":"2012-10-17","Statement":[]}`

// members is the text of every <member> element of an answer, in order.
func members(body string) []string {
	out := make([]string, 0, 8)

	for _, part := range strings.Split(body, "<member>")[1:] {
		value, _, _ := strings.Cut(part, "</member>")
		out = append(out, value)
	}

	return out
}

// ListIdentities pages by MaxItems and NextToken, in the order identities
// were verified, and refuses a page size or token that is no good.
func Test_listIdentities_paging(t *testing.T) {
	t.Parallel()

	s := newStack(t)

	for i := range 5 {
		s.sesOK("VerifyEmailIdentity", "EmailAddress", "u"+strconv.Itoa(i)+"@example.com")
	}

	var got []string

	token := ""
	pages := 0

	for {
		params := []string{"MaxItems", "2"}
		if token != "" {
			params = append(params, "NextToken", token)
		}

		page := s.sesOK("ListIdentities", params...)
		got = append(got, members(page.body)...)
		pages++
		token = page.field("NextToken")

		if token == "" {
			break
		}
	}

	assert.Equal(t, 3, pages)
	assert.Equal(t, []string{
		"u0@example.com", "u1@example.com", "u2@example.com", "u3@example.com", "u4@example.com",
	}, got)

	assert.Empty(t, s.sesOK("ListIdentities", "MaxItems", "5").field("NextToken"))
	s.sesErr("ValidationError", "ListIdentities", "MaxItems", "0")
	s.sesErr("ValidationError", "ListIdentities", "MaxItems", "1001")
	s.sesErr("InvalidParameterValue", "ListIdentities", "NextToken", "garbage")
}

// Identity policies are stored by name, listed sorted, read back by name, and
// deleted; they go with their identity.
func Test_identityPolicies(t *testing.T) {
	t.Parallel()

	s := newStack(t)

	s.sesErr("InvalidParameterValue", "PutIdentityPolicy", "Identity", sender, "PolicyName", "p", "Policy", policyDoc)

	s.sesOK("VerifyEmailIdentity", "EmailAddress", sender)
	s.sesOK("PutIdentityPolicy", "Identity", sender, "PolicyName", "b", "Policy", policyDoc)
	s.sesOK("PutIdentityPolicy", "Identity", sender, "PolicyName", "a", "Policy", policyDoc)
	s.sesOK("PutIdentityPolicy", "Identity", sender, "PolicyName", "a", "Policy", `{"Version":"x"}`)

	assert.Equal(t, []string{"a", "b"}, members(s.sesOK("ListIdentityPolicies", "Identity", sender).body))

	got := s.sesOK("GetIdentityPolicies", "Identity", sender, "PolicyNames.member.1", "a",
		"PolicyNames.member.2", "missing")
	assert.Contains(t, got.body, "<key>a</key>")
	assert.Contains(t, got.body, `{"Version":"x"}`)
	assert.NotContains(t, got.body, "missing")

	s.sesErr("InvalidPolicy", "PutIdentityPolicy", "Identity", sender, "PolicyName", "c", "Policy", "not json")
	s.sesErr("InvalidParameterValue", "PutIdentityPolicy", "Identity", sender, "PolicyName", "bad name",
		"Policy", policyDoc)

	s.sesOK("DeleteIdentityPolicy", "Identity", sender, "PolicyName", "a")
	s.sesOK("DeleteIdentityPolicy", "Identity", sender, "PolicyName", "a")
	assert.Equal(t, []string{"b"}, members(s.sesOK("ListIdentityPolicies", "Identity", sender).body))

	s.sesOK("DeleteIdentity", "Identity", sender)
	s.sesErr("InvalidParameterValue", "ListIdentityPolicies", "Identity", sender)
}

// The policy operations refuse an identity that is not verified, and accept
// an identity ARN for the identity.
func Test_identityPolicies_identityForms(t *testing.T) {
	t.Parallel()

	s := newStack(t)

	s.sesErr("InvalidParameterValue", "ListIdentityPolicies", "Identity", sender)
	s.sesErr("InvalidParameterValue", "GetIdentityPolicies", "Identity", sender, "PolicyNames.member.1", "p")
	s.sesErr("InvalidParameterValue", "DeleteIdentityPolicy", "Identity", sender, "PolicyName", "p")

	s.sesOK("VerifyEmailIdentity", "EmailAddress", sender)

	arn := "arn:aws:ses:us-east-1:000000000000:identity/" + sender
	s.sesOK("PutIdentityPolicy", "Identity", arn, "PolicyName", "p", "Policy", policyDoc)
	assert.Equal(t, []string{"p"}, members(s.sesOK("ListIdentityPolicies", "Identity", sender).body))
	assert.Equal(t, []string{"p"}, members(s.sesOK("ListIdentityPolicies", "Identity", arn).body))
	s.sesOK("DeleteIdentityPolicy", "Identity", arn, "PolicyName", "p")
	assert.Empty(t, members(s.sesOK("ListIdentityPolicies", "Identity", sender).body))
}

// Deleting a domain drops the policies and DKIM settings kept under an
// address that was sending only on that domain's verification; an address
// verified itself keeps them.
func Test_deleteIdentity_dropsDomainAddresses(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	s.sesOK("VerifyDomainIdentity", "Domain", "example.com")
	s.sesOK("VerifyEmailIdentity", "EmailAddress", "own@example.com")

	for _, who := range []string{"riding@example.com", "own@example.com"} {
		s.sesOK("PutIdentityPolicy", "Identity", who, "PolicyName", "p", "Policy", policyDoc)
		s.sesOK("SetIdentityDkimEnabled", "Identity", who, "DkimEnabled", "false")
	}

	s.sesOK("DeleteIdentity", "Identity", "example.com")

	s.sesErr("InvalidParameterValue", "ListIdentityPolicies", "Identity", "riding@example.com")
	assert.Equal(t, []string{"p"}, members(s.sesOK("ListIdentityPolicies", "Identity", "own@example.com").body))
	assert.Equal(t, "false", dkimEnabled(s, "own@example.com"))

	s.sesOK("VerifyDomainIdentity", "Domain", "example.com")
	assert.Empty(t, members(s.sesOK("ListIdentityPolicies", "Identity", "riding@example.com").body))
	assert.Equal(t, "true", dkimEnabled(s, "riding@example.com"))
}

// An identity holds at most 20 policies.
func Test_identityPolicies_limit(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	s.sesOK("VerifyDomainIdentity", "Domain", "example.com")

	for i := range 20 {
		s.sesOK("PutIdentityPolicy", "Identity", "example.com", "PolicyName", "p"+strconv.Itoa(i), "Policy", policyDoc)
	}

	s.sesErr("LimitExceeded", "PutIdentityPolicy", "Identity", "example.com", "PolicyName", "extra", "Policy", policyDoc)
	s.sesOK("PutIdentityPolicy", "Identity", "example.com", "PolicyName", "p0", "Policy", policyDoc)
}

func dkimEnabled(s *stack, identity string) string {
	s.t.Helper()

	return s.sesOK("GetIdentityDkimAttributes", "Identities.member.1", identity).field("DkimEnabled")
}

// SetIdentityDkimEnabled changes what GetIdentityDkimAttributes answers.
func Test_setIdentityDkimEnabled(t *testing.T) {
	t.Parallel()

	s := newStack(t)

	s.sesErr("InvalidParameterValue", "SetIdentityDkimEnabled", "Identity", "nobody.org", "DkimEnabled", "false")

	s.sesOK("VerifyDomainIdentity", "Domain", "example.com")
	assert.Equal(t, "true", dkimEnabled(s, "example.com"))

	s.sesOK("SetIdentityDkimEnabled", "Identity", "example.com", "DkimEnabled", "false")
	assert.Equal(t, "false", dkimEnabled(s, "example.com"))

	s.sesOK("SetIdentityDkimEnabled", "Identity", "example.com", "DkimEnabled", "true")
	assert.Equal(t, "true", dkimEnabled(s, "example.com"))
}

// Account sending is on until it is turned off, and every send is refused
// while it is off.
func Test_accountSendingEnabled(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	s.sesOK("VerifyEmailIdentity", "EmailAddress", sender)

	assert.Equal(t, "true", s.sesOK("GetAccountSendingEnabled").field("Enabled"))

	s.sesOK("UpdateAccountSendingEnabled", "Enabled", "false")
	assert.Equal(t, "false", s.sesOK("GetAccountSendingEnabled").field("Enabled"))

	s.sesErr("AccountSendingPausedException", "SendEmail", "Source", sender,
		"Destination.ToAddresses.member.1", recipient, "Message.Subject.Data", "s", "Message.Body.Text.Data", "b")
	s.sesErr("AccountSendingPausedException", "SendRawEmail", "RawMessage.Data", "RnJvbTogYUBiLmNvbQ==",
		"Source", sender, "Destinations.member.1", recipient)

	s.sesOK("UpdateAccountSendingEnabled", "Enabled", "true")
	assert.NotEmpty(t, s.sendEmail())
}

// A rule set's rules are reordered and moved, and each call refuses what AWS
// does.
func Test_receiptRules_order(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	s.sesOK("CreateReceiptRuleSet", "RuleSetName", "rs")

	for _, name := range []string{"c", "b", "a"} {
		s.sesOK("CreateReceiptRule", "RuleSetName", "rs", "Rule.Name", name)
	}

	order := func() []string {
		names := make([]string, 0, 4)

		for _, part := range strings.Split(s.sesOK("DescribeReceiptRuleSet", "RuleSetName", "rs").body, "<Name>")[2:] {
			name, _, _ := strings.Cut(part, "</Name>")
			names = append(names, name)
		}

		return names
	}

	require.Equal(t, []string{"a", "b", "c"}, order())

	s.sesOK("ReorderReceiptRuleSet", "RuleSetName", "rs", "RuleNames.member.1", "c", "RuleNames.member.2", "a",
		"RuleNames.member.3", "b")
	assert.Equal(t, []string{"c", "a", "b"}, order())

	s.sesErr("RuleDoesNotExist", "ReorderReceiptRuleSet", "RuleSetName", "rs", "RuleNames.member.1", "x")
	s.sesErr("RuleSetDoesNotExist", "ReorderReceiptRuleSet", "RuleSetName", "none")
	s.sesErr("InvalidParameterValue", "ReorderReceiptRuleSet", "RuleSetName", "rs", "RuleNames.member.1", "a")

	s.sesOK("SetReceiptRulePosition", "RuleSetName", "rs", "RuleName", "c", "After", "b")
	assert.Equal(t, []string{"a", "b", "c"}, order())

	s.sesOK("SetReceiptRulePosition", "RuleSetName", "rs", "RuleName", "c")
	assert.Equal(t, []string{"c", "a", "b"}, order())

	s.sesErr("RuleDoesNotExist", "SetReceiptRulePosition", "RuleSetName", "rs", "RuleName", "x")
	s.sesErr("RuleDoesNotExist", "SetReceiptRulePosition", "RuleSetName", "rs", "RuleName", "a", "After", "x")
	s.sesOK("SetReceiptRulePosition", "RuleSetName", "rs", "RuleName", "a", "After", "a")
	s.sesErr("RuleSetDoesNotExist", "SetReceiptRulePosition", "RuleSetName", "none", "RuleName", "a")
}

// IP address filters are listed in the order made and deleted; a name is used
// once and the policy and CIDR are checked.
func Test_receiptFilters(t *testing.T) {
	t.Parallel()

	s := newStack(t)

	s.sesOK("CreateReceiptFilter", "Filter.Name", "block", "Filter.IpFilter.Policy", "Block",
		"Filter.IpFilter.Cidr", "10.0.0.0/8")
	s.sesOK("CreateReceiptFilter", "Filter.Name", "allow", "Filter.IpFilter.Policy", "Allow",
		"Filter.IpFilter.Cidr", "1.2.3.4")

	list := s.sesOK("ListReceiptFilters").body
	assert.Less(t, strings.Index(list, "<Name>block</Name>"), strings.Index(list, "<Name>allow</Name>"))
	assert.Contains(t, list, "<Cidr>10.0.0.0/8</Cidr>")

	s.sesErr("AlreadyExists", "CreateReceiptFilter", "Filter.Name", "block", "Filter.IpFilter.Policy", "Block",
		"Filter.IpFilter.Cidr", "10.0.0.0/8")
	s.sesErr("InvalidParameterValue", "CreateReceiptFilter", "Filter.Name", "x", "Filter.IpFilter.Policy", "Maybe",
		"Filter.IpFilter.Cidr", "10.0.0.0/8")
	s.sesErr("InvalidParameterValue", "CreateReceiptFilter", "Filter.Name", "x", "Filter.IpFilter.Policy", "Block",
		"Filter.IpFilter.Cidr", "10.0.0.0/33")
	s.sesErr("InvalidParameterValue", "CreateReceiptFilter", "Filter.Name", "x", "Filter.IpFilter.Policy", "Block",
		"Filter.IpFilter.Cidr", "not-an-ip")

	for _, name := range []string{"a.b", "-a", "a-", "_", ""} {
		s.sesErr("InvalidParameterValue", "CreateReceiptFilter", "Filter.Name", name, "Filter.IpFilter.Policy", "Block",
			"Filter.IpFilter.Cidr", "10.0.0.0/8")
	}

	s.sesOK("CreateReceiptFilter", "Filter.Name", "a_-b", "Filter.IpFilter.Policy", "Block",
		"Filter.IpFilter.Cidr", "10.0.0.0/8")
	s.sesOK("DeleteReceiptFilter", "FilterName", "a_-b")

	s.sesOK("DeleteReceiptFilter", "FilterName", "block")
	s.sesOK("DeleteReceiptFilter", "FilterName", "block")
	assert.NotContains(t, s.sesOK("ListReceiptFilters").body, "block")
	assert.Contains(t, s.sesOK("ListReceiptFilters").body, "allow")
}

// Policies, DKIM settings, the sending switch and filters survive a snapshot
// and a restore.
func Test_snapshot_newState(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	s.sesOK("VerifyDomainIdentity", "Domain", "example.com")
	s.sesOK("PutIdentityPolicy", "Identity", "example.com", "PolicyName", "p", "Policy", policyDoc)
	s.sesOK("SetIdentityDkimEnabled", "Identity", "example.com", "DkimEnabled", "false")
	s.sesOK("UpdateAccountSendingEnabled", "Enabled", "false")
	s.sesOK("CreateReceiptFilter", "Filter.Name", "f", "Filter.IpFilter.Policy", "Block",
		"Filter.IpFilter.Cidr", "1.2.3.4")

	var first bytes.Buffer
	require.NoError(t, s.ses.Snapshot(&first))

	restored := newStack(t)
	require.NoError(t, restored.ses.Restore(bytes.NewReader(first.Bytes())))

	var second bytes.Buffer
	require.NoError(t, restored.ses.Snapshot(&second))
	require.Equal(t, first.String(), second.String())

	assert.Equal(t, []string{"p"}, members(restored.sesOK("ListIdentityPolicies", "Identity", "example.com").body))
	assert.Equal(t, "false",
		restored.sesOK("GetIdentityDkimAttributes", "Identities.member.1", "example.com").field("DkimEnabled"))
	assert.Equal(t, "false", restored.sesOK("GetAccountSendingEnabled").field("Enabled"))
	assert.Contains(t, restored.sesOK("ListReceiptFilters").body, "<Name>f</Name>")
}
