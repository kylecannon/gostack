package ses

import (
	"cmp"
	"context"
	"regexp"
	"slices"

	api "github.com/kylecannon/gostack/internal/api/ses"
)

// Receipt rule sets are kept and described; no mail is received, so no rule
// ever runs.

const (
	paramRuleSet = "ruleSetName"
	paramRule    = "rule.name"
	maxRuleName  = 64
)

var ruleNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

// checkRuleName is moto's _validate_name_param: letters, digits, '_', '.' and
// '-', starting and ending with a letter or digit, at most 64 long.
func checkRuleName(param, name string) error {
	if !ruleNamePattern.MatchString(name) || !alnum(name[0]) || !alnum(name[len(name)-1]) {
		return validationError("Value at '" + param + "' failed to satisfy constraint: " +
			"Member must satisfy regular expression pattern: ^[a-zA-Z0-9_.-]+$")
	}

	if len(name) > maxRuleName {
		return validationError("Not a valid " + param + ": " + name)
	}

	return nil
}

func alnum(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}

func errNoRuleSet(name string) error {
	return api.NewRuleSetDoesNotExistException("Rule set does not exist: " + name)
}

func errNoRule(name string) error {
	return api.NewRuleDoesNotExistException("Rule does not exist: " + name)
}

// addRuleSet adds an empty rule set. The caller holds s.mu for writing.
func (c *call) addRuleSet(name string, p *Provider) error {
	err := checkRuleName(paramRuleSet, name)
	if err != nil {
		return err
	}

	if _, ok := c.state.ruleSets[name]; ok {
		return api.NewAlreadyExistsException("Rule set already exists: " + name)
	}

	c.state.ruleSets[name] = &ruleSet{Name: name, Created: p.now().UTC()}

	return nil
}

// CreateReceiptRuleSet adds an empty rule set.
func (p *Provider) CreateReceiptRuleSet(
	ctx context.Context, in *api.CreateReceiptRuleSetInput,
) (*api.CreateReceiptRuleSetOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	err = c.addRuleSet(deref(in.RuleSetName), p)
	if err != nil {
		return nil, err
	}

	return &api.CreateReceiptRuleSetOutput{}, nil
}

// CloneReceiptRuleSet adds a rule set holding the rules of another, as
// LocalStack's does: the new set is made before the original is looked up.
func (p *Provider) CloneReceiptRuleSet(
	ctx context.Context, in *api.CloneReceiptRuleSetInput,
) (*api.CloneReceiptRuleSetOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name, original := deref(in.RuleSetName), deref(in.OriginalRuleSetName)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	err = c.addRuleSet(name, p)
	if err != nil {
		return nil, err
	}

	from, ok := s.ruleSets[original]
	if !ok {
		return nil, errNoRuleSet(original)
	}

	s.ruleSets[name].Rules = slices.Clone(from.Rules)

	return &api.CloneReceiptRuleSetOutput{}, nil
}

// CreateReceiptRule adds a rule at the start of a rule set, or after the rule
// After names.
func (p *Provider) CreateReceiptRule(
	ctx context.Context, in *api.CreateReceiptRuleInput,
) (*api.CreateReceiptRuleOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	var rule api.ReceiptRule
	if in.Rule != nil {
		rule = *in.Rule
	}

	setName, ruleName, after := deref(in.RuleSetName), deref(rule.Name), deref(in.After)

	err = checkRuleName(paramRuleSet, setName)
	if err != nil {
		return nil, err
	}

	err = checkRuleName(paramRule, ruleName)
	if err != nil {
		return nil, err
	}

	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	set, ok := s.ruleSets[setName]
	if !ok {
		return nil, errNoRuleSet(setName)
	}

	at := 0

	if after != "" {
		i, ok := set.rule(after)
		if !ok {
			return nil, errNoRule(after)
		}

		at = i + 1
	}

	if _, ok := set.rule(ruleName); ok {
		return nil, api.NewAlreadyExistsException("Rule already exists: " + ruleName)
	}

	set.Rules = slices.Insert(set.Rules, at, rule)

	return &api.CreateReceiptRuleOutput{}, nil
}

// ruleSetOf answers a rule set's metadata and rules. The caller holds s.mu.
func ruleSetOf(set *ruleSet) (*api.ReceiptRuleSetMetadata, []api.ReceiptRule) {
	return &api.ReceiptRuleSetMetadata{Name: new(set.Name), CreatedTimestamp: timeOf(set.Created)},
		slices.Clone(set.Rules)
}

// DescribeReceiptRuleSet answers a rule set and its rules in order.
func (p *Provider) DescribeReceiptRuleSet(
	ctx context.Context, in *api.DescribeReceiptRuleSetInput,
) (*api.DescribeReceiptRuleSetOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name := deref(in.RuleSetName)
	s := c.state

	s.mu.RLock()
	defer s.mu.RUnlock()

	set, ok := s.ruleSets[name]
	if !ok {
		return nil, errNoRuleSet(name)
	}

	meta, rules := ruleSetOf(set)

	return &api.DescribeReceiptRuleSetOutput{Metadata: meta, Rules: rules}, nil
}

// SetActiveReceiptRuleSet makes a rule set the active one or, with no name,
// leaves none active.
func (p *Provider) SetActiveReceiptRuleSet(
	ctx context.Context, in *api.SetActiveReceiptRuleSetInput,
) (*api.SetActiveReceiptRuleSetOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name := deref(in.RuleSetName)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	if name == "" {
		s.active = ""

		return &api.SetActiveReceiptRuleSetOutput{}, nil
	}

	err = checkRuleName(paramRuleSet, name)
	if err != nil {
		return nil, err
	}

	if _, ok := s.ruleSets[name]; !ok {
		return nil, errNoRuleSet(name)
	}

	s.active = name

	return &api.SetActiveReceiptRuleSetOutput{}, nil
}

// DescribeActiveReceiptRuleSet answers the active rule set, or nothing when
// none is active.
func (p *Provider) DescribeActiveReceiptRuleSet(
	ctx context.Context, _ *api.DescribeActiveReceiptRuleSetInput,
) (*api.DescribeActiveReceiptRuleSetOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := c.state

	s.mu.RLock()
	defer s.mu.RUnlock()

	set, ok := s.ruleSets[s.active]
	if !ok {
		return &api.DescribeActiveReceiptRuleSetOutput{}, nil
	}

	meta, rules := ruleSetOf(set)

	return &api.DescribeActiveReceiptRuleSetOutput{Metadata: meta, Rules: rules}, nil
}

// DeleteReceiptRuleSet removes a rule set that is not active. One that does
// not exist is no error.
func (p *Provider) DeleteReceiptRuleSet(
	ctx context.Context, in *api.DeleteReceiptRuleSetInput,
) (*api.DeleteReceiptRuleSetOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name := deref(in.RuleSetName)
	err = checkRuleName(paramRuleSet, name)
	if err != nil {
		return nil, err
	}

	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.ruleSets[name]; !ok {
		return &api.DeleteReceiptRuleSetOutput{}, nil
	}

	if s.active == name {
		return nil, api.NewCannotDeleteException("Cannot delete active rule set: " + name)
	}

	delete(s.ruleSets, name)

	return &api.DeleteReceiptRuleSetOutput{}, nil
}

// ListReceiptRuleSets lists every rule set by name, in one page.
func (p *Provider) ListReceiptRuleSets(
	ctx context.Context, _ *api.ListReceiptRuleSetsInput,
) (*api.ListReceiptRuleSetsOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := c.state

	s.mu.RLock()
	defer s.mu.RUnlock()

	sets := make([]*ruleSet, 0, len(s.ruleSets))
	for _, set := range s.ruleSets {
		sets = append(sets, set)
	}

	slices.SortFunc(sets, func(a, b *ruleSet) int { return cmp.Compare(a.Name, b.Name) })

	out := make([]api.ReceiptRuleSetMetadata, 0, len(sets))
	for _, set := range sets {
		meta, _ := ruleSetOf(set)
		out = append(out, *meta)
	}

	return &api.ListReceiptRuleSetsOutput{RuleSets: out}, nil
}

// DescribeReceiptRule answers one rule of a rule set.
func (p *Provider) DescribeReceiptRule(
	ctx context.Context, in *api.DescribeReceiptRuleInput,
) (*api.DescribeReceiptRuleOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	setName, ruleName := deref(in.RuleSetName), deref(in.RuleName)
	s := c.state

	s.mu.RLock()
	defer s.mu.RUnlock()

	set, ok := s.ruleSets[setName]
	if !ok {
		return nil, errNoRuleSet(setName)
	}

	i, ok := set.rule(ruleName)
	if !ok {
		return nil, errNoRule(ruleName)
	}

	rule := set.Rules[i]

	return &api.DescribeReceiptRuleOutput{Rule: &rule}, nil
}

// UpdateReceiptRule replaces the rule of the same name.
func (p *Provider) UpdateReceiptRule(
	ctx context.Context, in *api.UpdateReceiptRuleInput,
) (*api.UpdateReceiptRuleOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	var rule api.ReceiptRule
	if in.Rule != nil {
		rule = *in.Rule
	}

	setName := deref(in.RuleSetName)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	set, ok := s.ruleSets[setName]
	if !ok {
		return nil, errNoRuleSet(setName)
	}

	i, ok := set.rule(deref(rule.Name))
	if !ok {
		return nil, errNoRule(deref(rule.Name))
	}

	set.Rules[i] = rule

	return &api.UpdateReceiptRuleOutput{}, nil
}

// DeleteReceiptRule removes a rule. One that does not exist is no error, as in
// AWS.
func (p *Provider) DeleteReceiptRule(
	ctx context.Context, in *api.DeleteReceiptRuleInput,
) (*api.DeleteReceiptRuleOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	setName := deref(in.RuleSetName)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	set, ok := s.ruleSets[setName]
	if !ok {
		return nil, errNoRuleSet(setName)
	}

	if i, ok := set.rule(deref(in.RuleName)); ok {
		set.Rules = slices.Delete(set.Rules, i, i+1)
	}

	return &api.DeleteReceiptRuleOutput{}, nil
}

// ReorderReceiptRuleSet puts the rules of a rule set in the order given,
// which must name every rule once.
func (p *Provider) ReorderReceiptRuleSet(
	ctx context.Context, in *api.ReorderReceiptRuleSetInput,
) (*api.ReorderReceiptRuleSetOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	setName := deref(in.RuleSetName)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	set, ok := s.ruleSets[setName]
	if !ok {
		return nil, errNoRuleSet(setName)
	}

	ordered := make([]api.ReceiptRule, 0, len(in.RuleNames))

	for _, name := range in.RuleNames {
		i, ok := set.rule(name)
		if !ok {
			return nil, errNoRule(name)
		}

		if slices.ContainsFunc(ordered, func(r api.ReceiptRule) bool { return deref(r.Name) == name }) {
			return nil, invalidParameter("Rule " + name + " appears more than once in RuleNames.")
		}

		ordered = append(ordered, set.Rules[i])
	}

	if len(ordered) != len(set.Rules) {
		return nil, invalidParameter("RuleNames must name every rule of the rule set " + setName + ".")
	}

	set.Rules = ordered

	return &api.ReorderReceiptRuleSetOutput{}, nil
}

// SetReceiptRulePosition moves a rule to the start of its rule set, or after
// the rule After names.
func (p *Provider) SetReceiptRulePosition(
	ctx context.Context, in *api.SetReceiptRulePositionInput,
) (*api.SetReceiptRulePositionOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	setName, ruleName, after := deref(in.RuleSetName), deref(in.RuleName), deref(in.After)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	set, ok := s.ruleSets[setName]
	if !ok {
		return nil, errNoRuleSet(setName)
	}

	i, ok := set.rule(ruleName)
	if !ok {
		return nil, errNoRule(ruleName)
	}

	rule := set.Rules[i]
	rest := &ruleSet{Rules: slices.Delete(slices.Clone(set.Rules), i, i+1)}
	at := 0

	if after != "" && after != ruleName {
		j, ok := rest.rule(after)
		if !ok {
			return nil, errNoRule(after)
		}

		at = j + 1
	} else if after == ruleName {
		at = i
	}

	set.Rules = slices.Insert(rest.Rules, at, rule)

	return &api.SetReceiptRulePositionOutput{}, nil
}
