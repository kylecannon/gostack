package lambda

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/kylecannon/gostack/internal/account"
	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// statementIDCheck is the pattern a StatementId must match.
var statementIDCheck = regexp.MustCompile(`^[a-zA-Z0-9-_]+$`)

// accountCheck is a principal that is an account id.
var accountCheck = regexp.MustCompile(`^\d{12}$`)

// statement is one statement of a function's resource-based policy, its
// members in the order LocalStack's build_statement writes them.
type statement struct {
	Sid       string         `json:"Sid"`
	Effect    string         `json:"Effect"`
	Action    string         `json:"Action"`
	Resource  string         `json:"Resource"`
	Principal jsontext.Value `json:"Principal"`
	Condition *condition     `json:"Condition,omitzero"`
}

// condition is a statement's Condition, its keys in the order
// build_statement merges them.
type condition struct {
	StringEquals *stringEquals `json:"StringEquals,omitzero"`
	ArnLike      *arnLike      `json:"ArnLike,omitzero"`
}

type stringEquals struct {
	AuthType         string `json:"lambda:FunctionUrlAuthType,omitzero"`
	PrincipalOrgID   string `json:"aws:PrincipalOrgID,omitzero"`
	SourceAccount    string `json:"AWS:SourceAccount,omitzero"`
	EventSourceToken string `json:"lambda:EventSourceToken,omitzero"`
}

type arnLike struct {
	SourceARN string `json:"AWS:SourceArn"`
}

// policyDocument is the document GetPolicy answers.
type policyDocument struct {
	Version   string       `json:"Version"`
	ID        string       `json:"Id"`
	Statement []*statement `json:"Statement"`
}

// AddPermission adds a statement to the resource-based policy of a function,
// a version or an alias. gostack keeps the policy and answers it; it does not
// check it when a service invokes the function.
func (p *Provider) AddPermission(
	ctx context.Context, in *lambdaapi.AddPermissionInput,
) (*lambdaapi.AddPermissionOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), in.Qualifier)
	if err != nil {
		return nil, err
	}

	if t.qualifier == latest {
		return nil, invalidParameter("We currently do not support adding policies for $LATEST.")
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn, err := functionAt(s, t)
	if err != nil {
		return nil, err
	}

	revision, resource, err := fn.policyTarget(t)
	if err != nil {
		return nil, err
	}

	if str(in.RevisionId) != "" && *in.RevisionId != *revision {
		return nil, (&lambdaapi.PreconditionFailedException{Type: user()}).Err(
			"The Revision Id provided does not match the latest Revision Id. " +
				"Call the GetPolicy API to retrieve the latest Revision Id")
	}

	written, err := fn.addStatement(orLatest(t.qualifier), in, resource, account.Partition(t.region))
	if err != nil {
		return nil, err
	}

	*revision = newRevision()

	return &lambdaapi.AddPermissionOutput{Statement: &written}, nil
}

// addStatement adds the statement in asks for to the policy at key and
// answers it as json.dumps writes it. The caller holds the state's lock.
func (fn *function) addStatement(key string, in *lambdaapi.AddPermissionInput, resource, partition string) (
	string, error,
) {
	sid := str(in.StatementId)
	if !statementIDCheck.MatchString(sid) {
		return "", validation("1 validation error detected: Value '" + sid + "' at 'statementId' failed to " +
			"satisfy constraint: Member must satisfy regular expression pattern: ([a-zA-Z0-9-_]+)")
	}

	if slices.ContainsFunc(fn.Policies[key], func(st *statement) bool { return st.Sid == sid }) {
		return "", conflict("The statement id (" + sid + ") provided already exists. Please provide a new " +
			"statement id, or remove the existing statement.")
	}

	st, err := buildStatement(in, resource, partition)
	if err != nil {
		return "", err
	}

	written, err := pyStatement(st)
	if err != nil {
		return "", err
	}

	if fn.Policies == nil {
		fn.Policies = map[string][]*statement{}
	}

	fn.Policies[key] = append(slices.Clip(fn.Policies[key]), st)

	return written, nil
}

// RemovePermission removes a statement from a resource-based policy, and
// the policy with its last statement.
func (p *Provider) RemovePermission(
	ctx context.Context, in *lambdaapi.RemovePermissionInput,
) (*lambdaapi.RemovePermissionOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), in.Qualifier)
	if err != nil {
		return nil, err
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn := s.functions[t.name]
	if fn == nil {
		return nil, notFound("No policy found for: " + functionARN(t.name, t.account, t.region))
	}

	revision, _, err := fn.policyTarget(t)
	if err != nil {
		return nil, err
	}

	key := orLatest(t.qualifier)

	statements := fn.Policies[key]
	if len(statements) == 0 {
		return nil, notFound("No policy is associated with the given resource.")
	}

	sid := str(in.StatementId)

	i := slices.IndexFunc(statements, func(st *statement) bool { return st.Sid == sid })
	if i < 0 {
		return nil, notFound("Statement " + sid + " is not found in resource policy.")
	}

	if str(in.RevisionId) != "" && *in.RevisionId != *revision {
		return nil, preconditionFailed()
	}

	statements = slices.Delete(slices.Clone(statements), i, i+1)
	if len(statements) == 0 {
		delete(fn.Policies, key)
	} else {
		fn.Policies[key] = statements
	}

	*revision = newRevision()

	return &lambdaapi.RemovePermissionOutput{}, nil
}

// GetPolicy answers the resource-based policy of a function, a version or
// an alias, with the revision of what it is attached to.
func (p *Provider) GetPolicy(ctx context.Context, in *lambdaapi.GetPolicyInput) (*lambdaapi.GetPolicyOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), in.Qualifier)
	if err != nil {
		return nil, err
	}

	s := p.stateAt(t.account, t.region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	fn, err := functionAt(s, t)
	if err != nil {
		return nil, err
	}

	key := orLatest(t.qualifier)

	statements := fn.Policies[key]
	if len(statements) == 0 {
		return nil, notFound("The resource you requested does not exist.")
	}

	revision, _, err := fn.policyTarget(t)
	if err != nil {
		return nil, err
	}

	raw, err := json.Marshal(policyDocument{Version: "2012-10-17", ID: "default", Statement: statements})
	if err != nil {
		return nil, fmt.Errorf("encode policy: %w", err)
	}

	written, err := pyDumps(raw)
	if err != nil {
		return nil, err
	}

	return &lambdaapi.GetPolicyOutput{Policy: new(string(written)), RevisionId: new(*revision)}, nil
}

// policyTarget finds what t's qualifier attaches a policy to, as
// _resolve_fn_qualifier does: the revision that a change to the policy
// renews, and the ARN its statements name as their resource. The caller
// holds the state's lock.
func (fn *function) policyTarget(t target) (*string, string, error) {
	if t.qualifier == "" {
		return &fn.latest().RevisionID, functionARN(t.name, t.account, t.region), nil
	}

	arn := qualifiedARN(t.name, t.qualifier, t.account, t.region)

	if isAlias(t.qualifier) {
		a := fn.Aliases[t.qualifier]
		if a == nil {
			return nil, "", notFound("Cannot find alias arn: " + arn)
		}

		return &a.RevisionID, arn, nil
	}

	v := fn.Versions[t.qualifier]
	if v == nil {
		return nil, "", notFoundARN(arn)
	}

	return &v.RevisionID, arn, nil
}

// buildStatement is the statement AddPermission adds, as LocalStack's
// build_statement writes it.
func buildStatement(in *lambdaapi.AddPermissionInput, resource, partition string) (*statement, error) {
	principal := str(in.Principal)

	var who any

	switch {
	case strings.HasSuffix(principal, ".amazonaws.com"):
		who = map[string]string{"Service": principal}
	case accountCheck.MatchString(principal):
		who = map[string]string{"AWS": "arn:" + partition + ":iam::" + principal + ":root"}
	case strings.HasPrefix(principal, "arn:") && strings.Contains(principal, ":iam:"):
		who = map[string]string{"AWS": principal}
	case principal == "*":
		who = principal
	default:
		return nil, invalidParameter("The provided principal was invalid. Please check the principal and try again.")
	}

	raw, err := json.Marshal(who)
	if err != nil {
		return nil, fmt.Errorf("encode principal: %w", err)
	}

	st := &statement{
		Sid: str(in.StatementId), Effect: "Allow", Action: str(in.Action), Resource: resource, Principal: raw,
	}

	equals := stringEquals{
		AuthType: str(in.FunctionUrlAuthType), PrincipalOrgID: str(in.PrincipalOrgID),
		SourceAccount: str(in.SourceAccount), EventSourceToken: str(in.EventSourceToken),
	}

	var cond condition

	if equals != (stringEquals{}) {
		cond.StringEquals = &equals
	}

	if arn := str(in.SourceArn); arn != "" {
		cond.ArnLike = &arnLike{SourceARN: arn}
	}

	if cond != (condition{}) {
		st.Condition = &cond
	}

	return st, nil
}

// pyStatement is st as json.dumps writes it.
func pyStatement(st *statement) (string, error) {
	raw, err := json.Marshal(st)
	if err != nil {
		return "", fmt.Errorf("encode statement: %w", err)
	}

	written, err := pyDumps(raw)
	if err != nil {
		return "", err
	}

	return string(written), nil
}
