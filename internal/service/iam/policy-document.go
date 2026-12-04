package iam

import (
	"bytes"
	"encoding/json"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	api "github.com/kylecannon/gostack/internal/api/iam"
)

// The messages of moto's IAMPolicyDocumentValidator (moto/iam/policy_validation.py,
// the moto-ext LocalStack 8b9a79f pins), in the order it checks.
const (
	msgPolicySyntax    = "Syntax errors in policy."
	msgPolicyVersion   = "Policy document must be version 2012-10-17 or greater."
	msgPolicyLegacy    = "The policy failed legacy parsing"
	msgPolicySid       = "Statement IDs (SID) in a single policy must be unique."
	msgPolicyActions   = "Policy statement must contain actions."
	msgPolicyResources = "Policy statement must contain resources."

	documentVersion = "2012-10-17"

	keyAction      = "Action"
	keyNotAction   = "NotAction"
	keyResource    = "Resource"
	keyNotResource = "NotResource"

	// The bounds moto's _validate_iso_8601_datetime holds a date's fields to.
	minYear         = -292275054
	maxYear         = 292278993
	maxMonth        = 12
	maxDay          = 31
	maxHour         = 23
	maxMinute       = 59
	maxFraction     = 999999999
	dateFieldCount  = 3 // year, month and day
	timeFieldCount  = 3 // hours, minutes and seconds
	zoneFieldLength = 2
	decimal         = 10
)

var (
	policyTopElements = []string{"Version", "Id", "Statement", "Conditions"}
	policyVersions    = []string{"2008-10-17", documentVersion}
	statementElements = []string{
		"Sid", keyAction, keyNotAction, keyResource, keyNotResource, "Effect", "Principal", "NotPrincipal", "Condition",
	}
	policyEffects  = []string{"Allow", "Deny"}
	conditionTypes = []string{
		"StringEquals", "StringNotEquals", "StringEqualsIgnoreCase", "StringNotEqualsIgnoreCase", "StringLike",
		"StringNotLike", "NumericEquals", "NumericNotEquals", "NumericLessThan", "NumericLessThanEquals",
		"NumericGreaterThan", "NumericGreaterThanEquals", "DateEquals", "DateNotEquals", "DateLessThan",
		"DateLessThanEquals", "DateGreaterThan", "DateGreaterThanEquals", "Bool", "BinaryEquals", "IpAddress",
		"NotIpAddress", "ArnEquals", "ArnLike", "ArnNotEquals", "ArnNotLike", "Null",
	}
	conditionPrefixes = []string{"ForAnyValue:", "ForAllValues:"}

	// partitionNames is moto.utilities.utils.PARTITION_NAMES.
	partitionNames = []string{"aws-cn", "aws-us-gov", "aws-iso", "aws-iso-b", "aws-eusc", "aws"}

	// regionlessServices are the services whose resources moto refuses with a
	// region, with the message and the resource starts it allows one for.
	regionlessServices = map[string]struct {
		message string
		allowed []string
	}{
		"iam": {message: "IAM resource {resource} cannot contain region information."},
		"s3":  {message: "Resource {resource} can not contain region information.", allowed: []string{"accesspoint/"}},
	}

	iamResourceStarts = []string{
		"user/", "federated-user/", "role/", "group/", "instance-profile/", "mfa/", "server-certificate/",
		"policy/", "sms-mfa/", "saml-provider/", "oidc-provider/", "report/", "access-report/",
	}

	// invalidVendor matches a character an action's vendor may not hold.
	invalidVendor = regexp.MustCompile(`[^a-zA-Z0-9\-.]`)

	maxTimestamp = new(big.Int).SetUint64(1<<63 - 1)
)

// statement is one statement of a policy document, as json decodes it.
type statement = map[string]any

// checkPolicy refuses a permissions policy document as moto's
// IAMPolicyDocumentValidator does, with MalformedPolicyDocument and its
// message. moto runs it for CreatePolicy, CreatePolicyVersion and
// PutRolePolicy, and LocalStack overrides none of them. gostack stores the
// document and enforces nothing in it.
func checkPolicy(document string) error {
	if msg := policyDocumentError(document); msg != "" {
		return api.NewMalformedPolicyDocumentException(msg)
	}

	return nil
}

// policyDocumentError is the message moto's validator refuses document with,
// or "" when it accepts it. Its checks run in moto's order, and the first that
// fails gives the message.
func policyDocumentError(document string) string {
	top, statements, ok := policySyntax(document)
	if !ok {
		return msgPolicySyntax
	}

	if v, _ := top["Version"].(string); v != documentVersion {
		return msgPolicyVersion
	}

	resourceErr, ok := legacyParse(statements)
	if !ok {
		return msgPolicyLegacy
	}

	if !uniqueSids(statements) {
		return msgPolicySid
	}

	if !present(statements, keyAction, keyNotAction) {
		return msgPolicyActions
	}

	if resourceErr != "" {
		return resourceErr
	}

	for _, key := range []string{keyAction, keyNotAction} {
		if msg := actionPrefixError(statements, key); msg != "" {
			return msg
		}
	}

	if !present(statements, keyResource, keyNotResource) {
		return msgPolicyResources
	}

	return ""
}

// policySyntax decodes document and checks its shape: moto's _validate_syntax.
func policySyntax(document string) (map[string]any, []statement, bool) {
	raw := []byte(document)
	if !json.Valid(raw) {
		return nil, nil, false
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var decoded any
	if dec.Decode(&decoded) != nil {
		return nil, nil, false
	}

	top, ok := decoded.(map[string]any)
	if !ok {
		return nil, nil, false
	}

	for key := range top {
		if !slices.Contains(policyTopElements, key) {
			return nil, nil, false
		}
	}

	if v, found := top["Version"]; found {
		s, isString := v.(string)
		if !isString || !slices.Contains(policyVersions, s) {
			return nil, nil, false
		}
	}

	if id, found := top["Id"]; found {
		if _, isString := id.(string); !isString {
			return nil, nil, false
		}
	}

	statements, ok := statementsOf(top["Statement"])
	if !ok {
		return nil, nil, false
	}

	return top, statements, true
}

// statementsOf is the Statement element as a list, each one checked.
func statementsOf(v any) ([]statement, bool) {
	var items []any

	switch v := v.(type) {
	case map[string]any:
		items = []any{v}
	case []any:
		items = v
	default:
		return nil, false
	}

	if len(items) == 0 {
		return nil, false
	}

	statements := make([]statement, len(items))

	for i, item := range items {
		s, ok := item.(map[string]any)
		if !ok || !statementSyntax(s) {
			return nil, false
		}

		statements[i] = s
	}

	return statements, true
}

// statementSyntax is moto's _validate_statement_syntax.
func statementSyntax(s statement) bool {
	for key := range s {
		if !slices.Contains(statementElements, key) {
			return false
		}
	}

	if has(s, keyResource) && has(s, keyNotResource) || has(s, keyAction) && has(s, keyNotAction) {
		return false
	}

	// The effect's case is checked later, by legacyParse.
	effect, ok := s["Effect"].(string)
	if !ok || !slices.ContainsFunc(policyEffects, func(e string) bool { return strings.EqualFold(e, effect) }) {
		return false
	}

	for _, key := range []string{keyAction, keyNotAction, keyResource, keyNotResource} {
		if v, found := s[key]; found && !isStringOrStrings(v) {
			return false
		}
	}

	if c, found := s["Condition"]; found && !conditionSyntax(c) {
		return false
	}

	if sid, found := s["Sid"]; found {
		if _, isString := sid.(string); !isString {
			return false
		}
	}

	return true
}

func has(s statement, key string) bool {
	_, found := s[key]

	return found
}

// isStringOrStrings reports whether v is a string or a list of strings.
func isStringOrStrings(v any) bool {
	switch v := v.(type) {
	case string:
		return true
	case []any:
		for _, e := range v {
			if _, ok := e.(string); !ok {
				return false
			}
		}

		return true
	default:
		return false
	}
}

// conditionSyntax is moto's _validate_condition_syntax: a map of operators to
// maps whose values are strings or lists, and an operator moto does not know
// only with nothing under it.
func conditionSyntax(c any) bool {
	operators, ok := c.(map[string]any)
	if !ok {
		return false
	}

	for operator, v := range operators {
		values, isMap := v.(map[string]any)
		if !isMap {
			return false
		}

		for _, value := range values {
			switch value.(type) {
			case string, []any:
			default:
				return false
			}
		}

		if !slices.Contains(conditionTypes, stripCondition(operator)) && len(values) > 0 {
			return false
		}
	}

	return true
}

// stripCondition removes the set prefix and the IfExists suffix of a
// condition operator.
func stripCondition(operator string) string {
	for _, prefix := range conditionPrefixes {
		if after, found := strings.CutPrefix(operator, prefix); found {
			operator = after

			break
		}
	}

	return strings.TrimSuffix(operator, "IfExists")
}

// legacyParse is the part of moto's validator that answers "The policy failed
// legacy parsing": the effects, case-sensitive this time, the date conditions
// and the resources. It also returns the resource format error moto records
// on the way, which it answers only after the SID and action checks.
func legacyParse(statements []statement) (string, bool) {
	for _, s := range statements {
		if !slices.Contains(policyEffects, s["Effect"].(string)) { //nolint:forcetypeassert // statementSyntax checked it.
			return "", false
		}

		operators, _ := s["Condition"].(map[string]any)
		for operator, values := range operators {
			isDate := strings.HasPrefix(stripCondition(operator), "Date")
			if isDate && !dateValues(values.(map[string]any)) { //nolint:forcetypeassert // conditionSyntax checked it.
				return "", false
			}
		}
	}

	resourceErr := ""

	for _, key := range []string{keyResource, keyNotResource} {
		for _, s := range statements {
			v, found := s[key]
			if !found {
				continue
			}

			// moto checks a list in reverse sorted order, and a later error
			// replaces an earlier one.
			for _, r := range descending(v) {
				if msg := resourceFormatError(r); msg != "" {
					resourceErr = msg
				}
			}

			if resourceErr == "" && !legacyResource(v) {
				return "", false
			}
		}
	}

	return resourceErr, true
}

// descending is a Resource element's strings, a list in reverse sorted order.
func descending(v any) []string {
	if s, ok := v.(string); ok {
		return []string{s}
	}

	items, _ := v.([]any)
	out := make([]string, len(items))

	for i, e := range items {
		out[i], _ = e.(string)
	}

	slices.Sort(out)
	slices.Reverse(out)

	return out
}

// legacyResource is moto's _legacy_parse_resource_like. For a list it tests
// the third character where the string case tests the third field, as moto
// does.
func legacyResource(v any) bool {
	if s, ok := v.(string); ok {
		if s == "*" {
			return true
		}

		fields := strings.Split(s, ":")

		return (strings.Count(s, ":") >= 5 || !strings.Contains(s, "::")) && len(fields) > 2 && fields[2] != ""
	}

	items, _ := v.([]any)
	for _, e := range items {
		r, _ := e.(string)
		if r == "*" {
			continue
		}

		if strings.Count(r, ":") < 5 && strings.Contains(r, "::") || utf8.RuneCountInString(r) < 3 {
			return false
		}
	}

	return true
}

// resourceFormatError is moto's _validate_resource_format: the message for a
// resource that is not "*" or an ARN moto accepts, or "".
func resourceFormatError(resource string) string {
	if resource == "*" {
		return ""
	}

	_, rest, found := strings.Cut(resource, ":")
	if !found {
		return "Resource " + resource + ` must be in ARN format or "*".`
	}

	partition, rest, found := strings.Cut(rest, ":")
	if partition != "*" && !slices.Contains(partitionNames, partition) {
		return partitionError(partition, rest)
	}

	if !found {
		return "Resource vendor must be fully qualified and cannot contain regexes."
	}

	service, region, _ := strings.Cut(rest, ":")
	_, afterRegion, _ := strings.Cut(region, ":")
	_, resourceID, _ := strings.Cut(afterRegion, ":")

	// region is everything after the service, so it starts with ":" exactly
	// when the region field is empty.
	if rule, ok := regionlessServices[service]; ok && !strings.HasPrefix(region, ":") &&
		!hasAnyPrefix(resourceID, rule.allowed) {
		return strings.ReplaceAll(rule.message, "{resource}", resource)
	}

	if service == "iam" && !hasAnyPrefix(resourceID, iamResourceStarts) {
		return `IAM resource path must either be "*" or start with ` + strings.Join(iamResourceStarts, ", ") + "."
	}

	return ""
}

// partitionError is moto's message for a partition it does not know, which
// fills the fields the resource leaves out with "*".
func partitionError(partition, rest string) string {
	fields := strings.Split(rest, ":")
	field := func(i int) string {
		if i < len(fields) {
			return fields[i]
		}

		return "*"
	}

	first := "*"
	if fields[0] != "" || len(fields) > 1 {
		first = fields[0]
	}

	last := "*"
	if len(fields) > 3 { //nolint:mnd // the fourth field onwards is the resource.
		last = strings.Join(fields[3:], ":")
	}

	return `Partition "` + partition + `" is not valid for resource "arn:` + partition + ":" + first + ":" +
		field(1) + ":" + field(2) + ":" + last + `".` //nolint:mnd // the second and third fields.
}

func hasAnyPrefix(s string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(s, p) })
}

// uniqueSids reports whether no two statements share a non-empty Sid.
func uniqueSids(statements []statement) bool {
	seen := make(map[string]bool, len(statements))

	for _, s := range statements {
		sid, _ := s["Sid"].(string)
		if sid == "" {
			continue
		}

		if seen[sid] {
			return false
		}

		seen[sid] = true
	}

	return true
}

// present reports whether every statement has key or notKey, a list of them
// not empty: moto's _validate_action_like_exist and _validate_resource_exist.
func present(statements []statement, key, notKey string) bool {
	for _, s := range statements {
		v, found := s[key]
		if !found {
			v, found = s[notKey]
		}

		if !found {
			return false
		}

		if items, isList := v.([]any); isList && len(items) == 0 {
			return false
		}
	}

	return true
}

// actionPrefixError is moto's _validate_action_like_for_prefixes for key.
func actionPrefixError(statements []statement, key string) string {
	for _, s := range statements {
		v, found := s[key]
		if !found {
			continue
		}

		actions := []any{v}
		if items, isList := v.([]any); isList {
			actions = items
		}

		for _, a := range actions {
			action, _ := a.(string)
			if msg := actionPrefix(action); msg != "" {
				return msg
			}
		}
	}

	return ""
}

// actionPrefix is moto's _validate_action_prefix.
func actionPrefix(action string) string {
	parts := strings.Split(action, ":")

	switch {
	case len(parts) == 1 && parts[0] != "*":
		return "Actions/Conditions must be prefaced by a vendor, e.g., iam, sdb, ec2, etc."
	case len(parts) > 2: //nolint:mnd // a vendor and an action.
		return "Actions/Condition can contain only one colon."
	case parts[0] != "*" && invalidVendor.MatchString(parts[0]):
		return "Vendor " + parts[0] + " is not valid"
	default:
		return ""
	}
}

// dateValues reports whether every value of a Date condition parses as moto's
// _legacy_parse_date_condition_value parses it.
func dateValues(values map[string]any) bool {
	for _, v := range values {
		items := []any{v}
		if list, isList := v.([]any); isList {
			items = list
		}

		for _, item := range items {
			s, ok := item.(string)
			if !ok || !dateValue(s) {
				return false
			}
		}
	}

	return true
}

// dateValue is an ISO 8601 time when it holds "t" or "-", otherwise a
// timestamp from 0 to 2^63-1.
func dateValue(v string) bool {
	lower := strings.ToLower(v)
	if strings.Contains(lower, "t") || strings.Contains(v, "-") {
		return iso8601(lower)
	}

	n, ok := pyInt(v)

	return ok && n.Sign() >= 0 && n.Cmp(maxTimestamp) <= 0
}

// iso8601 is moto's _validate_iso_8601_datetime of a lower-cased value. It
// checks each field's range, not that the fields are all there.
func iso8601(dt string) bool {
	datePart, timePart, _ := strings.Cut(dt, "t")

	negative := strings.HasPrefix(datePart, "-")
	dateFields := strings.Split(strings.TrimPrefix(datePart, "-"), "-")

	year := dateFields[0]
	if negative {
		year = "-" + year
	}

	if !pyIntIn(year, minYear, maxYear) ||
		len(dateFields) > 1 && !pyIntIn(dateFields[1], 1, maxMonth) ||
		len(dateFields) > 2 && !pyIntIn(dateFields[2], 1, maxDay) ||
		len(dateFields) > dateFieldCount {
		return false
	}

	timeFields := strings.Split(timePart, ":")
	if timeFields[0] != "" && !pyIntIn(timeFields[0], 0, maxHour) ||
		len(timeFields) > 1 && !pyIntIn(timeFields[1], 0, maxMinute) {
		return false
	}

	if len(timeFields) < timeFieldCount {
		return true
	}

	return isoSeconds(timeFields[2])
}

// isoSeconds checks the seconds field, with its fraction and its zone.
func isoSeconds(field string) bool {
	seconds := field

	switch {
	case strings.Contains(field, "z"):
		var zone string

		seconds, zone, _ = strings.Cut(field, "z")
		if zone != "" {
			return false
		}
	case strings.Contains(field, "+"):
		var zone string

		seconds, zone, _ = strings.Cut(field, "+")

		hours, minutes, hasMinutes := strings.Cut(zone, ":")
		if utf8.RuneCountInString(hours) != zoneFieldLength || !pyIntIn(hours, 0, maxHour) {
			return false
		}

		if hasMinutes && (utf8.RuneCountInString(minutes) != zoneFieldLength || !pyIntIn(minutes, 0, maxMinute)) {
			return false
		}
	default:
	}

	whole, fraction, hasFraction := strings.Cut(seconds, ".")

	return pyIntIn(whole, 0, maxMinute) && (!hasFraction || pyIntIn(fraction, 0, maxFraction))
}

// pyIntIn reports whether s parses as Python's int() parses it, to a value
// from lo to hi.
func pyIntIn(s string, lo, hi int64) bool {
	n, ok := pyInt(s)

	return ok && n.Cmp(big.NewInt(lo)) >= 0 && n.Cmp(big.NewInt(hi)) <= 0
}

// pyInt parses s as Python's int() does: surrounding white space, a sign, and
// ASCII digits with single underscores between them. Python's int() also takes
// the other Unicode decimal digits; pyInt refuses them.
func pyInt(s string) (*big.Int, bool) {
	s = strings.TrimSpace(s)

	sign := ""
	if s != "" && (s[0] == '+' || s[0] == '-') {
		sign, s = s[:1], s[1:]
	}

	if s == "" || s[0] == '_' || s[len(s)-1] == '_' || strings.Contains(s, "__") {
		return nil, false
	}

	digits := strings.ReplaceAll(s, "_", "")
	for i := range len(digits) {
		if digits[i] < '0' || digits[i] > '9' {
			return nil, false
		}
	}

	n, ok := new(big.Int).SetString(sign+digits, decimal)

	return n, ok
}
