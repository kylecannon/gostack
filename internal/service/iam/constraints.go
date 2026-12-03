package iam

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/kylecannon/gostack/internal/protocol/constraint"
)

// The constraints of the string and integer shapes the served operations
// take, copied from the botocore model (specs/botocore/iam), which
// Test_constraintsMatchTheModel checks them against. Neither moto nor
// LocalStack checks them, so a name like "" or one of 65 characters was
// stored and then refused by Restore. The ARNs, the documents, the version
// IDs, the markers and the tags are left to the checks that give moto's and
// LocalStack's own answers for them.
//
//nolint:mnd // the model's bounds, which Test_constraintsMatchTheModel checks.
var (
	roleNameRule         = newStringRule("roleNameType", `[\w+=,.@-]+`, 1, 64)
	userNameRule         = newStringRule("userNameType", `[\w+=,.@-]+`, 1, 64)
	existingUserNameRule = newStringRule("existingUserNameType", `[\w+=,.@-]+`, 1, 128)
	policyNameRule       = newStringRule("policyNameType", `[\w+=,.@-]+`, 1, 128)
	pathRule             = newStringRule("pathType", `(\u002F)|(\u002F[\u0021-\u007E]+\u002F)`, 1, 512)
	policyPathRule       = newStringRule("policyPathType", `((/[A-Za-z0-9\.,\+@=_-]+)*)/`, 1, 512)
	pathPrefixRule       = newStringRule("pathPrefixType", `\u002F[\u0021-\u007F]*`, 1, 512)
	accessKeyIDRule      = newStringRule("accessKeyIdType", `[\w]+`, 16, 128)
	roleDescriptionRule  = newStringRule("roleDescriptionType",
		`[\u0009\u000A\u000D\u0020-\u007E\u00A1-\u00FF]*`, 0, 1000)
	policyDescriptionRule = newStringRule("policyDescriptionType", "", 0, 1000)

	maxItemsRule           = intRule{shape: "maxItemsType", min: 1, max: 1000}
	maxSessionDurationRule = intRule{shape: "roleMaxSessionDurationType", min: 3600, max: 43200}
)

// The rule texts of AWS's constraint messages, as the generated checks write
// them (codegen/cmd/gostack-codegen/emit_validate.go).
const (
	ruleMinLength = "Member must have length greater than or equal to "
	ruleMaxLength = "Member must have length less than or equal to "
	ruleMinValue  = "Member must have value greater than or equal to "
	ruleMaxValue  = "Member must have value less than or equal to "
	rulePattern   = "Member must satisfy regular expression pattern: "
)

// javaUnicode is a \uXXXX escape of a model pattern, which Go writes \x{XXXX}.
var javaUnicode = regexp.MustCompile(`\\u([0-9A-Fa-f]{4})`)

// stringRule is the pattern and the length bounds of a string shape. A zero
// min or an empty pattern is not checked.
type stringRule struct {
	shape    string
	pattern  string
	min, max int
	compiled *constraint.Pattern
}

// intRule is the value bounds of an integer shape.
type intRule struct {
	shape    string
	min, max int32
}

// newStringRule returns the rule of a string shape, its pattern compiled the
// first time it is used.
func newStringRule(shape, pattern string, minLength, maxLength int) stringRule {
	r := stringRule{shape: shape, pattern: pattern, min: minLength, max: maxLength}
	if pattern != "" {
		r.compiled = constraint.NewPattern("^(?:" + javaUnicode.ReplaceAllString(pattern, `\x{$1}`) + ")$")
	}

	return r
}

// member is one member of a request and the rule of its shape: a string or an
// integer, the other left nil.
type member struct {
	name string
	str  *string
	num  *int32
	sr   *stringRule
	ir   *intRule
}

// text is the member name of a string with its rule.
func text(name string, v *string, r *stringRule) member {
	return member{name: lowerFirst(name), str: v, sr: r}
}

// number is the member name of an integer with its rule.
func number(name string, v *int32, r *intRule) member {
	return member{name: lowerFirst(name), num: v, ir: r}
}

// lowerFirst is a member name as AWS's messages give it: "RoleName" is
// 'roleName', as in the recorded 'serviceSpecificCredentialId'.
func lowerFirst(name string) string {
	if name == "" {
		return name
	}

	return strings.ToLower(name[:1]) + name[1:]
}

// validate checks the members a request sets, in the order given, which is
// the model's, and answers every failure at once in AWS's "N validation
// errors detected" ValidationError. A member that is not set is not checked:
// the dispatcher refuses a missing required one first. The value is left out
// of each failure, as the only IAM messages AWS has been recorded giving
// (test_iam.py, serviceSpecificCredentialId and status) leave it out.
func validate(members ...member) error {
	var r constraint.Report

	for i := range members {
		m := &members[i]

		switch {
		case m.str != nil:
			m.sr.check(&r, m.name, *m.str)
		case m.num != nil:
			m.ir.check(&r, m.name, *m.num)
		default:
		}
	}

	if r.Failed() {
		return validationError(r.Message())
	}

	return nil
}

// check records the failures of v: the pattern first, then the length, as AWS
// orders them.
func (sr *stringRule) check(r *constraint.Report, name, v string) {
	if sr.compiled != nil && !sr.compiled.MatchString(v) {
		r.Hidden(nil, name, rulePattern+sr.pattern)
	}

	n := constraint.Length(v)

	if sr.min > 0 && n < sr.min {
		r.Hidden(nil, name, ruleMinLength+strconv.Itoa(sr.min))
	}

	if sr.max > 0 && n > sr.max {
		r.Hidden(nil, name, ruleMaxLength+strconv.Itoa(sr.max))
	}
}

// check records the failures of v.
func (ir *intRule) check(r *constraint.Report, name string, v int32) {
	if v < ir.min {
		r.Hidden(nil, name, ruleMinValue+strconv.Itoa(int(ir.min)))
	}

	if v > ir.max {
		r.Hidden(nil, name, ruleMaxValue+strconv.Itoa(int(ir.max)))
	}
}
