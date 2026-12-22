package lambda

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/kylecannon/gostack/internal/account"
	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/awserr"
)

// The patterns are LocalStack's (services/lambda_/api_utils.py), anchored the
// way Python's re.match applies them: at the start, and at the end only where
// the pattern says so. A Python class written [a-zA-Z0-9-_] is [a-zA-Z0-9_-].
//
//nolint:lll // each is one pattern
var (
	// functionLocator reads a name, a partial ARN or a full ARN, with or
	// without a qualifier (FUNCTION_NAME_REGEX).
	functionLocator = regexp.MustCompile(`^(?:arn:aws[a-zA-Z-]*:lambda:)?(?:([a-z]{2}(?:-gov)?-[a-z]+-\d):)?(?:(\d{12}):)?(?:function:)?([a-zA-Z0-9_.-]+)(?::(\$LATEST(?:\.PUBLISHED)?|[a-zA-Z0-9_-]+))?`)
	// functionNameCheck is what a FunctionName must match whole
	// (AWS_FUNCTION_NAME_REGEX).
	functionNameCheck = regexp.MustCompile(`^(?:arn:(?:aws[a-zA-Z-]*)?:lambda:)?(?:[a-z]{2}(?:(?:-gov)|(?:-iso[a-z]?))?-[a-z]+-\d:)?(?:\d{12}:)?(?:function:)?[a-zA-Z0-9_.-]+(?::(?:\$LATEST(?:\.PUBLISHED)?|[a-zA-Z0-9_-]+))?$`)
	// qualifierCheck is QUALIFIER_REGEX: $LATEST at the start, or a whole
	// string of the characters a qualifier may hold.
	qualifierCheck = regexp.MustCompile(`^(?:\$LATEST(?:\\.PUBLISHED)?|[a-zA-Z0-9_$-]+$)`)
	// versionCheck is a published version's qualifier.
	versionCheck = regexp.MustCompile(`^[0-9]+$`)
	// aliasChars is an alias name's characters; an alias is never all digits.
	aliasChars = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	// mappingID is an event source mapping's UUID in a taggable ARN.
	mappingID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	// roleCheck is ROLE_REGEX, matched at the start only.
	roleCheck = regexp.MustCompile(`^arn:(?:aws[a-zA-Z-]*)?:iam::\d{12}:role/?[a-zA-Z_0-9+=,.@\-_/]+`)
)

// The patterns AWS prints in a failed FunctionName check.
//
//nolint:lll // each is one pattern AWS prints whole
const (
	arnNamePatternGet    = `(arn:(aws[a-zA-Z-]*)?:lambda:)?((eusc-)?[a-z]{2}((-gov)|(-iso([a-z]?)))?-[a-z]+-\d{1}:)?(\d{12}:)?(function:)?([a-zA-Z0-9-_\.]+)(:(\$LATEST(\.PUBLISHED)?|[a-zA-Z0-9-_]+))?`
	arnNamePatternCreate = `(arn:(aws[a-zA-Z-]*)?:lambda:)?((eusc-)?[a-z]{2}((-gov)|(-iso([a-z]?)))?-[a-z]+-\d{1}:)?(\d{12}:)?(function:)?([a-zA-Z0-9-_]+)(:(\$LATEST|[a-zA-Z0-9-_]+))?`
	rolePattern          = `arn:(aws[a-zA-Z-]*)?:iam::\d{12}:role/?[a-zA-Z_0-9+=,.@\-_/]+`
	taggableARNPattern   = `arn:(aws[a-zA-Z-]*):lambda:(eusc-)?[a-z]{2}((-gov)|(-iso([a-z]?)))?-[a-z]+-\d{1}:\d{12}:(function:[a-zA-Z0-9-_]+(:(\$LATEST|[a-zA-Z0-9-_]+))?|layer:([a-zA-Z0-9-_]+)|code-signing-config:csc-[a-z0-9]{17}|event-source-mapping:[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|capacity-provider:[a-zA-Z0-9-_]+)`
)

// The operations whose names the FunctionName checks differ by.
const (
	opCreateFunction = "CreateFunction"
	opDeleteFunction = "DeleteFunction"
	opGetFunction    = "GetFunction"
	// opUpdateFunctionCode carries an inline zip, as CreateFunction does.
	opUpdateFunctionCode = "UpdateFunctionCode"
	// opUpdateFunctionConfiguration takes Environment, as CreateFunction does.
	opUpdateFunctionConfiguration = "UpdateFunctionConfiguration"
)

// latest is the qualifier of the unpublished version.
const latest = "$LATEST"

// locator is what a FunctionName names: the function, and the qualifier,
// account and region its ARN form carries, each empty when absent.
type locator struct {
	name, qualifier, account, region string
}

// locate reads a FunctionName. The name is empty when nothing matches.
func locate(nameOrARN string) locator {
	m := functionLocator.FindStringSubmatch(nameOrARN)
	if m == nil {
		return locator{}
	}

	return locator{region: m[1], account: m[2], name: m[3], qualifier: m[4]}
}

// isVersion reports whether a qualifier names a published version.
func isVersion(qualifier string) bool {
	return versionCheck.MatchString(qualifier)
}

// isAlias reports whether a qualifier names an alias: its characters, and
// not all digits.
func isAlias(qualifier string) bool {
	return aliasChars.MatchString(qualifier) && !isVersion(qualifier)
}

// isRole reports whether s is a role ARN as Lambda checks one.
func isRole(s string) bool {
	return roleCheck.MatchString(s)
}

// functionARN is the unqualified ARN of a function.
func functionARN(name, accountID, region string) string {
	return "arn:" + account.Partition(region) + ":lambda:" + region + ":" + accountID + ":function:" + name
}

// qualifiedARN is a function's ARN with a qualifier, $LATEST when empty.
func qualifiedARN(name, qualifier, accountID, region string) string {
	if qualifier == "" {
		qualifier = latest
	}

	return functionARN(name, accountID, region) + ":" + qualifier
}

// arnOf is the ARN with the qualifier when there is one, without otherwise.
func arnOf(name, qualifier, accountID, region string) string {
	if qualifier == "" {
		return functionARN(name, accountID, region)
	}

	return qualifiedARN(name, qualifier, accountID, region)
}

// validateFunctionName is the failed checks of a FunctionName for an
// operation, each as AWS words it.
func validateFunctionName(nameOrARN, operation string) []string {
	loc := locate(nameOrARN)
	pattern := arnNamePatternCreate
	maxLength := 170

	switch operation {
	case opGetFunction, "Invoke", "InvokeWithResponseStream", "InvokeAsync":
		pattern = arnNamePatternGet
	case opCreateFunction:
		if loc.name == nameOrARN {
			maxLength = 64
		} else {
			maxLength = 140
		}
	case opDeleteFunction:
		maxLength = 140
		pattern = arnNamePatternGet
	default:
	}

	var failed []string

	if !functionNameCheck.MatchString(nameOrARN) || loc.name == "" {
		failed = append(failed, "Value '"+nameOrARN+"' at 'functionName' failed to satisfy constraint: "+
			"Member must satisfy regular expression pattern: "+pattern)
		if operation != opCreateFunction {
			return failed
		}
	}

	if len([]rune(nameOrARN)) > maxLength {
		failed = append(failed, "Value '"+nameOrARN+"' at 'functionName' failed to satisfy constraint: "+
			"Member must have length less than or equal to "+strconv.Itoa(maxLength))
	}

	return failed
}

// qualifierMax is the longest qualifier.
const qualifierMax = 128

// validateQualifier is the failed checks of a Qualifier.
func validateQualifier(qualifier string) []string {
	var failed []string

	if len([]rune(qualifier)) > qualifierMax {
		failed = append(failed, "Value '"+qualifier+"' at 'qualifier' failed to satisfy constraint: "+
			"Member must have length less than or equal to 128")
	}

	if !qualifierCheck.MatchString(qualifier) {
		failed = append(failed, "Value '"+qualifier+"' at 'qualifier' failed to satisfy constraint: "+
			`Member must satisfy regular expression pattern: \$(LATEST(\.PUBLISHED)?)|[a-zA-Z0-9-_$]+`)
	}

	return failed
}

// validationMessage joins failed checks into AWS's "N validation errors
// detected: ..." message.
func validationMessage(failed []string) string {
	plural := ""
	if len(failed) > 1 {
		plural = "s"
	}

	return strconv.Itoa(len(failed)) + " validation error" + plural + " detected: " + strings.Join(failed, "; ")
}

// resourceBasedOperations are the operations a resource-based policy can
// grant, which may name a function of another account.
var resourceBasedOperations = map[string]bool{
	"CreateAlias": true, "DeleteAlias": true, opDeleteFunction: true, "DeleteFunctionConcurrency": true,
	"DeleteFunctionEventInvokeConfig": true, "DeleteProvisionedConcurrencyConfig": true, "GetAlias": true,
	opGetFunction: true, "GetFunctionConcurrency": true, "GetFunctionConfiguration": true,
	"GetFunctionEventInvokeConfig": true, "GetPolicy": true, "GetProvisionedConcurrencyConfig": true,
	"Invoke": true, "InvokeAsync": true, "InvokeWithResponseStream": true, "ListAliases": true,
	"ListFunctionEventInvokeConfigs":    true,
	"ListProvisionedConcurrencyConfigs": true, "ListTags": true, "ListVersionsByFunction": true,
	"PublishVersion": true, "PutFunctionConcurrency": true, "PutFunctionEventInvokeConfig": true,
	"PutProvisionedConcurrencyConfig": true, "TagResource": true, "UntagResource": true, "UpdateAlias": true,
	opUpdateFunctionCode: true, "UpdateFunctionEventInvokeConfig": true,
}

// target is the function a call names, resolved against the call's account
// and region: the name, the qualifier (empty when none) and where it lives.
type target struct {
	name, qualifier, account, region string
	// mapping is set when the name is an event source mapping's UUID, which
	// only a Resource ARN names.
	mapping bool
}

// resolve reads a FunctionName and an optional Qualifier as LocalStack's
// get_name_and_qualifier does, with the account and region an ARN names in
// place of the call's.
func (c *call) resolve(nameOrARN string, qualifier *string) (target, error) {
	loc := locate(nameOrARN)

	if !resourceBasedOperations[c.operation] && loc.account != "" && loc.account != c.account {
		return target{}, errAccessDenied()
	}

	if loc.region != "" && loc.region != c.region {
		return target{}, notFound("Functions from '" + loc.region + "' are not reachable in this region ('" +
			c.region + "')")
	}

	var failed []string
	if nameOrARN != "" {
		failed = append(failed, validateFunctionName(nameOrARN, c.operation)...)
	}

	if qualifier != nil && *qualifier != "" {
		failed = append(failed, validateQualifier(*qualifier)...)
	}

	if len(failed) > 0 {
		msg := validationMessage(failed)
		if c.operation == opCreateFunction && nameOrARN == loc.name && loc.qualifier == "" && loc.region == "" {
			return target{}, invalidParameter(msg)
		}

		return target{}, validation(msg)
	}

	q := loc.qualifier
	if qualifier != nil && *qualifier != "" {
		if loc.qualifier != "" && loc.qualifier != *qualifier {
			return target{}, invalidParameter(
				"The derived qualifier from the function name does not match the specified qualifier.")
		}

		q = *qualifier
	}

	t := target{name: loc.name, qualifier: q, account: loc.account, region: loc.region}
	if t.account == "" {
		t.account = c.account
	}

	if t.region == "" {
		t.region = c.region
	}

	return t, nil
}

// Errors, each as LocalStack raises it. An error LocalStack raises with
// Type="User" carries that member.
func user() *string {
	s := "User"

	return &s
}

func notFound(msg string) error {
	return (&lambdaapi.ResourceNotFoundException{Type: user()}).Err(msg)
}

func invalidParameter(msg string) error {
	return (&lambdaapi.InvalidParameterValueException{Type: user()}).Err(msg)
}

func conflict(msg string) error {
	return (&lambdaapi.ResourceConflictException{Type: user()}).Err(msg)
}

// exists is CreateFunction's answer for a name in use, which LocalStack
// raises without Type.
func exists(name string) error {
	return lambdaapi.NewResourceConflictException("Function already exist: " + name)
}

func preconditionFailed() error {
	return (&lambdaapi.PreconditionFailedException{Type: user()}).Err(
		"The Revision Id provided does not match the latest Revision Id. " +
			"Call the GetFunction/GetAlias API to retrieve the latest Revision Id")
}

// validation is a ValidationException, which the model does not list.
func validation(msg string) error {
	return &awserr.Error{
		Code: "ValidationException", Message: msg, StatusCode: http.StatusBadRequest,
		Fault: awserr.FaultSender,
	}
}

// accessDeniedCode is the code of an AccessDeniedException.
const accessDeniedCode = "AccessDeniedException"

// errAccessDenied is LocalStack's AccessDeniedException(None) for a call on
// a function of another account that no resource policy can grant.
func errAccessDenied() error {
	return &awserr.Error{Code: accessDeniedCode, StatusCode: http.StatusForbidden, Fault: awserr.FaultSender}
}

// serviceError is LocalStack's LambdaServiceException, a 500.
func serviceError(msg string) error {
	return &awserr.Error{
		Code: "ServiceException", Message: msg, StatusCode: http.StatusInternalServerError,
		Fault: awserr.FaultReceiver,
	}
}

// tooLarge is LocalStack's RequestEntityTooLargeException.
func tooLarge(msg string) *awserr.Error {
	return &awserr.Error{
		Code: "RequestEntityTooLargeException", Message: msg,
		StatusCode: http.StatusRequestEntityTooLarge, Fault: awserr.FaultSender,
	}
}
