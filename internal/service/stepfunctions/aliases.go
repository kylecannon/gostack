package stepfunctions

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/protocol"
)

// aliasNamePattern is the pattern AWS quotes when it refuses an alias name.
const aliasNamePattern = `^(?=.*[a-zA-Z_\-\.])[a-zA-Z0-9_\-\.]+$`

// Routing bounds: one or two versions whose weights add up to 100.
const (
	maxRoutes   = 2
	totalWeight = 100
)

// checkAliasName refuses an alias name longer than 80 characters or one that
// is not letters, digits, '_', '-' and '.' with at least one that is not a
// digit.
func checkAliasName(name string) error {
	if utf8.RuneCountInString(name) > maxNameLength {
		return sfnapi.NewValidationException("1 validation error detected: Value '" + name +
			"' at 'name' failed to satisfy constraint: Member must have length less than or equal to 80")
	}

	allowed := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.'
	}
	digit := func(r rune) bool { return r >= '0' && r <= '9' }

	if name == "" || strings.ContainsFunc(name, func(r rune) bool { return !allowed(r) }) ||
		!strings.ContainsFunc(name, func(r rune) bool { return !digit(r) }) {
		return sfnapi.NewValidationException("1 validation error detected: Value '" + name +
			"' at 'name' failed to satisfy constraint: Member must satisfy regular expression pattern: " + aliasNamePattern)
	}

	return nil
}

// routesOf is a request's routing configuration.
func routesOf(in []sfnapi.RoutingConfigurationListItem) []route {
	routes := make([]route, len(in))
	for i, item := range in {
		routes[i] = route{VersionARN: deref(item.StateMachineVersionArn)}
		if item.Weight != nil {
			routes[i].Weight = *item.Weight
		}
	}

	return routes
}

// checkRoutes refuses a routing configuration that is not one or two distinct
// versions of one machine with weights from 0 to 100 that add up to 100, in
// the order LocalStack checks, with AWS's texts. It returns the machine's ARN.
// The caller holds the State's lock.
func (s *State) checkRoutes(routes []route) (string, error) {
	arns := versionARNs(routes)
	received := "[" + strings.Join(arns, ", ") + "]"

	err := checkRouteShape(routes, arns, received)
	if err != nil {
		return "", err
	}

	machineARN := ""

	for _, arn := range arns {
		v := s.versions[arn]
		if v == nil {
			return "", sfnapi.NewValidationException(
				"Routing configuration must contain state machine version ARNs. Received: " + received)
		}

		if machineARN != "" && v.MachineARN != machineARN {
			return "", sfnapi.NewValidationException("Routing configuration must contain state machine version " +
				"ARNs of the same state machine. Received: " + received)
		}

		machineARN = v.MachineARN
	}

	return machineARN, nil
}

// versionARNs is the version ARN of each route, in order.
func versionARNs(routes []route) []string {
	arns := make([]string, len(routes))
	for i, r := range routes {
		arns[i] = r.VersionARN
	}

	return arns
}

// checkRouteShape refuses a routing configuration of no route, of more than
// two, of one version twice, or of weights out of 0..100 or not adding up to
// 100. received is the version ARNs as AWS quotes them.
func checkRouteShape(routes []route, arns []string, received string) error {
	if len(routes) < 1 || len(routes) > maxRoutes {
		items := make([]string, len(routes))
		for i, r := range routes {
			items[i] = "RoutingConfigurationListItem(stateMachineVersionArn=" + r.VersionARN +
				", weight=" + strconv.Itoa(int(r.Weight)) + ")"
		}

		bound := "less than or equal to 2"
		if len(routes) < 1 {
			bound = "greater than or equal to 1"
		}

		return sfnapi.NewValidationException("1 validation error detected: Value '[" + strings.Join(items, ", ") +
			"]' at 'routingConfiguration' failed to satisfy constraint: Member must have length " + bound)
	}

	for i := range arns {
		if slices.Contains(arns[:i], arns[i]) {
			return sfnapi.NewValidationException(
				"Routing configuration must contain distinct state machine version ARNs. Received: " + received)
		}
	}

	sum := 0
	weights := make([]string, len(routes))

	for i, r := range routes {
		switch {
		case r.Weight < 0:
			return sfnapi.NewValidationException("Invalid value for parameter routingConfiguration[" +
				strconv.Itoa(i+1) + "].weight, value: " + strconv.Itoa(int(r.Weight)) + ", valid min value: 0")
		case r.Weight > totalWeight:
			return sfnapi.NewValidationException("1 validation error detected: Value '" + strconv.Itoa(int(r.Weight)) +
				"' at 'routingConfiguration." + strconv.Itoa(i+1) +
				".member.weight' failed to satisfy constraint: Member must have value less than or equal to 100")
		}

		sum += int(r.Weight)
		weights[i] = strconv.Itoa(int(r.Weight))
	}

	if sum != totalWeight {
		return sfnapi.NewValidationException(
			"Sum of routing configuration weights must equal 100. Received: [" + strings.Join(weights, ", ") + "]")
	}

	return nil
}

// routingOutput is the routing configuration as the API answers it.
func routingOutput(routes []route) []sfnapi.RoutingConfigurationListItem {
	out := make([]sfnapi.RoutingConfigurationListItem, len(routes))
	for i, r := range routes {
		out[i] = sfnapi.RoutingConfigurationListItem{StateMachineVersionArn: new(r.VersionARN), Weight: new(r.Weight)}
	}

	return out
}

// CreateStateMachineAlias stores an alias that routes to one or two versions of
// a machine, or answers with the one there is when its description and routing
// match.
func (p *Provider) CreateStateMachineAlias(
	ctx context.Context, in *sfnapi.CreateStateMachineAliasInput,
) (*sfnapi.CreateStateMachineAliasOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name := deref(in.Name)

	err = checkAliasName(name)
	if err != nil {
		return nil, err
	}

	routes := routesOf(in.RoutingConfiguration)

	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()

	machineARN, err := s.checkRoutes(routes)
	if err != nil {
		return nil, err
	}

	arn := machineARN + ":" + name

	if a := s.aliases[arn]; a != nil {
		if a.Description != deref(in.Description) || !slices.Equal(a.Routing, routes) {
			return nil, sfnapi.NewConflictException("Failed to create alias because an alias with the same name " +
				"and a different routing configuration already exists.")
		}

		return createAliasOutput(a), nil
	}

	now := p.now().UTC()
	a := &alias{
		Name: name, ARN: arn, MachineARN: machineARN, Description: deref(in.Description), Routing: routes,
		Created: now, Updated: now,
	}
	s.aliases[arn] = a

	return createAliasOutput(a), nil
}

// createAliasOutput is CreateStateMachineAlias's answer for a.
func createAliasOutput(a *alias) *sfnapi.CreateStateMachineAliasOutput {
	return &sfnapi.CreateStateMachineAliasOutput{
		StateMachineAliasArn: new(a.ARN), CreationDate: &protocol.Time{Time: a.Created},
	}
}

// DescribeStateMachineAlias answers with an alias.
func (p *Provider) DescribeStateMachineAlias(
	ctx context.Context, in *sfnapi.DescribeStateMachineAliasInput,
) (*sfnapi.DescribeStateMachineAliasOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.StateMachineAliasArn)

	err = checkAliasARN(arn)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()

	a := s.aliases[arn]
	if a == nil {
		return nil, errResourceMissing
	}

	out := &sfnapi.DescribeStateMachineAliasOutput{
		StateMachineAliasArn: new(a.ARN), Name: new(a.Name), RoutingConfiguration: routingOutput(a.Routing),
		CreationDate: &protocol.Time{Time: a.Created}, UpdateDate: &protocol.Time{Time: a.Updated},
	}
	if a.Description != "" {
		out.Description = new(a.Description)
	}

	return out, nil
}

// UpdateStateMachineAlias changes an alias's description or routing.
func (p *Provider) UpdateStateMachineAlias(
	ctx context.Context, in *sfnapi.UpdateStateMachineAliasInput,
) (*sfnapi.UpdateStateMachineAliasOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.StateMachineAliasArn)

	err = checkAliasARN(arn)
	if err != nil {
		return nil, err
	}

	if deref(in.Description) == "" && len(in.RoutingConfiguration) == 0 {
		return nil, sfnapi.NewMissingRequiredParameter(
			"Either the description or the RoutingConfiguration must be specified")
	}

	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()

	var (
		routes     []route
		machineARN string
	)

	if in.RoutingConfiguration != nil {
		routes = routesOf(in.RoutingConfiguration)

		machineARN, err = s.checkRoutes(routes)
		if err != nil {
			return nil, err
		}
	}

	a := s.aliases[arn]
	if a == nil {
		return nil, errResourceMissing
	}

	// An alias routes to versions of its own machine only, so deleting
	// another machine never leaves it routing to a version there is not.
	if len(routes) > 0 && machineARN != a.MachineARN {
		return nil, sfnapi.NewValidationException("Routing configuration must contain state machine version " +
			"ARNs of the same state machine. Received: [" + strings.Join(versionARNs(routes), ", ") + "]")
	}

	if in.Description != nil {
		a.Description = *in.Description
	}

	if len(routes) > 0 {
		a.Routing = routes
	}

	a.Updated = p.now().UTC()

	return &sfnapi.UpdateStateMachineAliasOutput{UpdateDate: &protocol.Time{Time: a.Updated}}, nil
}

// DeleteStateMachineAlias deletes an alias. One that does not exist is deleted
// already.
func (p *Provider) DeleteStateMachineAlias(
	ctx context.Context, in *sfnapi.DeleteStateMachineAliasInput,
) (*sfnapi.DeleteStateMachineAliasOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.StateMachineAliasArn)

	err = checkAliasARN(arn)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.aliases, arn)

	return &sfnapi.DeleteStateMachineAliasOutput{}, nil
}

// ListStateMachineAliases answers with a machine's aliases, oldest first, a
// page at a time. A token that starts no page is refused.
func (p *Provider) ListStateMachineAliases(
	ctx context.Context, in *sfnapi.ListStateMachineAliasesInput,
) (*sfnapi.ListStateMachineAliasesOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkPaging(in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}

	arn := deref(in.StateMachineArn)

	err = checkMachineARN(arn)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.machines[arn] == nil {
		return nil, sfnapi.NewInvalidArn("Invalid arn: " + arn)
	}

	var aliases []*alias

	for _, a := range s.aliases {
		if a.MachineARN == arn {
			aliases = append(aliases, a)
		}
	}

	slices.SortFunc(aliases, func(a, b *alias) int {
		return cmp.Or(a.Created.Compare(b.Created), strings.Compare(a.ARN, b.ARN))
	})

	items := make([]sfnapi.StateMachineAliasListItem, 0, len(aliases))
	found := in.NextToken == nil

	for _, a := range aliases {
		items = append(items, sfnapi.StateMachineAliasListItem{
			StateMachineAliasArn: new(a.ARN), CreationDate: &protocol.Time{Time: a.Created},
		})
		found = found || tokenOf(a.ARN) == *in.NextToken
	}

	if !found {
		return nil, sfnapi.NewInvalidToken("Invalid Token: 'Invalid token'")
	}

	items, next := page(items, func(i sfnapi.StateMachineAliasListItem) string { return *i.StateMachineAliasArn },
		in.NextToken, pageSize(in.MaxResults))

	return &sfnapi.ListStateMachineAliasesOutput{StateMachineAliases: items, NextToken: next}, nil
}
