package iam

import (
	"encoding/json"
	"regexp"
	"strings"

	api "github.com/kylecannon/gostack/internal/api/iam"
)

// policyArnPattern is LocalStack's POLICY_ARN_REGEX (services/iam/provider.py):
// the ARN of a customer managed policy or an AWS managed one.
var policyArnPattern = regexp.MustCompile(`^arn:[^:]+:iam::(?:\d{12}|aws):policy/.*`)

// encodeDocument writes a policy document as AWS returns it, URL-encoded, as
// Python's urllib.parse.quote does, which moto uses: every byte but the
// letters, the digits, "_.-~" and "/" becomes %XX. A space is %20, never "+".
func encodeDocument(document string) string {
	const (
		hex = "0123456789ABCDEF"
		// escaped is the length of one escaped byte: %XX.
		escaped = 3
	)

	var b strings.Builder

	b.Grow(len(document) * escaped)

	for i := range len(document) {
		c := document[i]
		if isUnreserved(c) {
			b.WriteByte(c)

			continue
		}

		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&0x0f])
	}

	return b.String()
}

// isUnreserved reports whether quote leaves c as it is.
func isUnreserved(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	default:
		return c == '_' || c == '.' || c == '-' || c == '~' || c == '/'
	}
}

// checkTrustPolicy refuses an AssumeRolePolicyDocument that is not json, as
// LocalStack's create_role does. Nothing else in it is checked.
func checkTrustPolicy(document string) error {
	if !json.Valid([]byte(document)) {
		return api.NewMalformedPolicyDocumentException("This policy contains invalid Json")
	}

	return nil
}

// checkPolicy refuses a permissions policy document that is not a json
// object, with moto's message for one it cannot parse. moto checks the
// statements further; gostack does not, since it enforces no policy.
func checkPolicy(document string) error {
	var object map[string]json.RawMessage
	if json.Unmarshal([]byte(document), &object) != nil {
		return api.NewMalformedPolicyDocumentException("Syntax errors in policy.")
	}

	return nil
}

// checkPolicyArn refuses an ARN that names no policy, as LocalStack's
// attach_role_policy does, with its message.
func checkPolicyArn(arn string) error {
	if !policyArnPattern.MatchString(arn) {
		return validationError("Invalid ARN:  Could not be parsed!")
	}

	return nil
}

// path is the path a request gives, "/" when it gives none.
func path(given *string) string {
	if given == nil || *given == "" {
		return "/"
	}

	return *given
}
