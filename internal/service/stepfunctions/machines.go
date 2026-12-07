package stepfunctions

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

// statusActive is the status of every state machine: one is deleted at once.
const statusActive = "ACTIVE"

// maxNameLength is the longest name of a state machine, alias or activity.
const maxNameLength = 80

// nameForbidden are the characters AWS refuses in a state machine name, besides
// whitespace and control characters.
const nameForbidden = "<>{}[]?*\"#%\\^|~`$&,;:/"

// checkName refuses a state machine name AWS does not accept.
func checkName(name string) error {
	valid := name != "" && utf8.RuneCountInString(name) <= maxNameLength &&
		!strings.ContainsFunc(name, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r) || strings.ContainsRune(nameForbidden, r)
		})
	if !valid {
		return sfnapi.NewInvalidName("Invalid Name: '" + name + "'")
	}

	return nil
}

// checkDefinition checks a definition for a machine of type kind.
func checkDefinition(definition, kind string) error {
	if diags := asl.Validate(definition, asl.Options{Express: kind == typeExpress}); diags != nil {
		return sfnapi.NewInvalidDefinition(asl.InvalidDefinitionMessage(diags))
	}

	return nil
}

// CreateStateMachine stores a new state machine, or answers with the one there
// is when name, definition, type, logging and tracing all match it. The log
// group a logging configuration names is checked through CloudWatch Logs with
// no lock held.
func (p *Provider) CreateStateMachine(
	ctx context.Context, in *sfnapi.CreateStateMachineInput,
) (*sfnapi.CreateStateMachineOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	publish := in.Publish != nil && *in.Publish
	if !publish && deref(in.VersionDescription) != "" {
		return nil, sfnapi.NewValidationException("Version description can only be set when publish is true")
	}

	b, err := bodyOf(in)
	if err != nil {
		return nil, err
	}

	name := deref(in.Name)
	arn := c.machineARN(name)

	out, err := c.state.existing(arn, &b)
	if out != nil || err != nil {
		return out, err
	}

	err = p.checkNew(ctx, name, &b)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.mu.Lock()
	defer s.mu.Unlock()

	// Another create may have stored the name while the log group was checked.
	out, err = s.existingLocked(arn, &b)
	if out != nil || err != nil {
		return out, err
	}

	m := &machine{Name: name, ARN: arn, Created: p.now().UTC(), body: b}
	for _, t := range in.Tags {
		m.setTag(deref(t.Key), deref(t.Value))
	}

	s.machines[m.ARN] = m

	out = m.createOutput()
	if publish {
		v := s.publish(m, deref(in.VersionDescription), p.now().UTC())
		out.StateMachineVersionArn = new(v.ARN)
	}

	return out, nil
}

// bodyOf is the machine a create asks for, refused when its type or logging
// configuration is not one AWS accepts.
func bodyOf(in *sfnapi.CreateStateMachineInput) (body, error) {
	b := body{
		RoleARN: deref(in.RoleArn), Type: cmp.Or(deref(in.Type), typeStandard),
		Tracing: tracingOf(in.TracingConfiguration), Encryption: encryptionOf(in.EncryptionConfiguration),
	}
	b.withDefinition(deref(in.Definition))

	if b.Type != typeStandard && b.Type != typeExpress {
		return b, sfnapi.NewValidationException("1 validation error detected: Value '" + b.Type +
			"' at 'type' failed to satisfy constraint: Member must satisfy enum value set: [STANDARD, EXPRESS]")
	}

	var err error

	b.Logging, err = loggingOf(in.LoggingConfiguration)

	return b, err
}

// checkNew refuses a new machine's name, log group or definition, in that
// order, as LocalStack checks them after the name is found to be free.
func (p *Provider) checkNew(ctx context.Context, name string, b *body) error {
	err := checkName(name)
	if err != nil {
		return err
	}

	err = p.checkLogGroup(ctx, &b.Logging)
	if err != nil {
		return err
	}

	return checkDefinition(b.Definition, b.Type)
}

// createOutput is CreateStateMachine's answer for m.
func (m *machine) createOutput() *sfnapi.CreateStateMachineOutput {
	return &sfnapi.CreateStateMachineOutput{StateMachineArn: new(m.ARN), CreationDate: &protocol.Time{Time: m.Created}}
}

// existing answers a create of the machine arn with b when there is one: with
// the machine when it matches, StateMachineAlreadyExists when it does not. It
// returns nil, nil when there is no such machine. A machine's ARN is its
// name's in the State's place, so one name has one ARN.
func (s *State) existing(arn string, b *body) (*sfnapi.CreateStateMachineOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.existingLocked(arn, b)
}

// existingLocked is existing with the lock held.
func (s *State) existingLocked(arn string, b *body) (*sfnapi.CreateStateMachineOutput, error) {
	m := s.machines[arn]
	if m == nil {
		return nil, nil //nolint:nilnil // no machine of that name: the create goes on
	}

	same := m.Definition == b.Definition && m.Type == b.Type && m.Logging.equal(&b.Logging) &&
		equalPtr(m.Tracing, b.Tracing)
	if !same {
		return nil, sfnapi.NewStateMachineAlreadyExists("State Machine Already Exists: '" + m.ARN + "'")
	}

	return m.createOutput(), nil
}

// equalPtr reports whether a and b are both nil or point to equal values.
func equalPtr[T comparable](a, b *T) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// tracingOf is whether a tracing configuration turns tracing on, nil when
// there is none.
func tracingOf(in *sfnapi.TracingConfiguration) *bool {
	if in == nil {
		return nil
	}

	return new(in.Enabled != nil && *in.Enabled)
}

// encryptionOf is a request's encryption configuration, nil when there is none.
func encryptionOf(in *sfnapi.EncryptionConfiguration) *encryption {
	if in == nil {
		return nil
	}

	return &encryption{Type: deref(in.Type), KMSKeyID: in.KmsKeyId, ReusePeriod: in.KmsDataKeyReusePeriodSeconds}
}

// describe is the DescribeStateMachine answer for b.
func (b *body) describe(arn, name string, created protocol.Time) *sfnapi.DescribeStateMachineOutput {
	out := &sfnapi.DescribeStateMachineOutput{
		StateMachineArn: new(arn), Name: new(name), Status: new(statusActive), Definition: new(b.Definition),
		RoleArn: new(b.RoleARN), Type: new(b.Type), CreationDate: &created, LoggingConfiguration: b.Logging.output(),
		TracingConfiguration: &sfnapi.TracingConfiguration{Enabled: new(b.Tracing != nil && *b.Tracing)},
		VariableReferences:   b.variableReferences(),
	}

	if b.RevisionID != "" {
		out.RevisionId = new(b.RevisionID)
	}

	if b.Encryption != nil {
		out.EncryptionConfiguration = &sfnapi.EncryptionConfiguration{
			Type: new(b.Encryption.Type), KmsKeyId: b.Encryption.KMSKeyID,
			KmsDataKeyReusePeriodSeconds: b.Encryption.ReusePeriod,
		}
	}

	return out
}

// DescribeStateMachine answers with a state machine or one of its versions.
func (p *Provider) DescribeStateMachine(
	ctx context.Context, in *sfnapi.DescribeStateMachineInput,
) (*sfnapi.DescribeStateMachineOutput, error) {
	c, err := p.callOf(ctx)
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

	if m := s.machines[arn]; m != nil {
		return m.describe(m.ARN, m.Name, protocol.Time{Time: m.Created}), nil
	}

	if v := s.versions[arn]; v != nil {
		out := v.describe(v.ARN, v.Name, protocol.Time{Time: v.Created})
		if v.Description != "" {
			out.Description = new(v.Description)
		}

		return out, nil
	}

	return nil, machineMissing(arn)
}

// ListStateMachines answers with the state machines in name order, a page at a
// time.
func (p *Provider) ListStateMachines(
	ctx context.Context, in *sfnapi.ListStateMachinesInput,
) (*sfnapi.ListStateMachinesOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkPaging(in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.mu.Lock()

	items := make([]sfnapi.StateMachineListItem, 0, len(s.machines))
	for _, m := range s.machines {
		items = append(items, sfnapi.StateMachineListItem{
			StateMachineArn: new(m.ARN), Name: new(m.Name), Type: new(m.Type),
			CreationDate: &protocol.Time{Time: m.Created},
		})
	}

	s.mu.Unlock()

	slices.SortFunc(items, func(a, b sfnapi.StateMachineListItem) int {
		return cmp.Or(strings.Compare(*a.Name, *b.Name), strings.Compare(*a.StateMachineArn, *b.StateMachineArn))
	})

	items, next := page(items, func(i sfnapi.StateMachineListItem) string { return *i.StateMachineArn },
		in.NextToken, pageSize(in.MaxResults))

	return &sfnapi.ListStateMachinesOutput{StateMachines: items, NextToken: next}, nil
}

// UpdateStateMachine changes a state machine's definition, role, logging or
// tracing. A change starts a new revision; publish also publishes the
// revision, or answers with the version already published from it.
func (p *Provider) UpdateStateMachine(
	ctx context.Context, in *sfnapi.UpdateStateMachineInput,
) (*sfnapi.UpdateStateMachineOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.StateMachineArn)

	err = checkMachineARN(arn)
	if err != nil {
		return nil, err
	}

	publish := in.Publish != nil && *in.Publish
	s := c.state

	kind, err := s.checkUpdate(arn, in)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	m := s.machines[arn]
	if m == nil {
		return nil, machineMissing(arn)
	}

	// The machine was deleted and created again as the other type while the
	// definition was checked: check it again for this one.
	if in.Definition != nil && m.Type != kind {
		err = checkDefinition(*in.Definition, m.Type)
		if err != nil {
			return nil, err
		}
	}

	next, err := m.updated(in)
	if err != nil {
		return nil, err
	}

	if next.Definition != m.Definition || next.RoleARN != m.RoleARN || !next.Logging.equal(&m.Logging) ||
		!equalPtr(next.Tracing, m.Tracing) {
		next.RevisionID = p.newRevisionID()
	}

	m.body = next
	now := p.now().UTC()

	out := &sfnapi.UpdateStateMachineOutput{UpdateDate: &protocol.Time{Time: now}}
	if m.RevisionID != "" {
		out.RevisionId = new(m.RevisionID)
	}

	if publish {
		out.StateMachineVersionArn = new(s.publish(m, deref(in.VersionDescription), now).ARN)
	}

	return out, nil
}

// checkUpdate refuses an update of a machine there is not, of nothing, or to a
// definition AWS does not accept, in the order LocalStack checks them, and
// returns the machine's type. The definition is checked with no lock held, as
// CreateStateMachine checks it.
func (s *State) checkUpdate(arn string, in *sfnapi.UpdateStateMachineInput) (string, error) {
	s.mu.Lock()

	kind, found := "", false
	if m := s.machines[arn]; m != nil {
		kind, found = m.Type, true
	}

	s.mu.Unlock()

	if !found {
		return "", machineMissing(arn)
	}

	if deref(in.Definition) == "" && deref(in.RoleArn) == "" && in.LoggingConfiguration == nil &&
		in.TracingConfiguration == nil {
		return "", sfnapi.NewMissingRequiredParameter("Either the definition, the role ARN, the LoggingConfiguration, " +
			"or the TracingConfiguration must be specified")
	}

	if in.Definition != nil {
		err := checkDefinition(*in.Definition, kind)
		if err != nil {
			return "", err
		}
	}

	return kind, nil
}

// updated is m's body with what an update changes, refused when the new
// logging configuration is not one AWS accepts. The caller has checked the
// definition. A definition that is the same JSON as m's keeps m's text.
func (m *machine) updated(in *sfnapi.UpdateStateMachineInput) (body, error) {
	next := m.body

	if in.Definition != nil {
		if !sameJSON(*in.Definition, m.Definition) {
			next.withDefinition(*in.Definition)
		}
	}

	if in.LoggingConfiguration != nil {
		var err error

		next.Logging, err = loggingOf(in.LoggingConfiguration)
		if err != nil {
			return next, err
		}
	}

	if deref(in.RoleArn) != "" {
		next.RoleARN = *in.RoleArn
	}

	if in.TracingConfiguration != nil {
		next.Tracing = tracingOf(in.TracingConfiguration)
	}

	if in.EncryptionConfiguration != nil {
		next.Encryption = encryptionOf(in.EncryptionConfiguration)
	}

	return next, nil
}

// sameJSON reports whether two definitions are the same JSON value, however
// each is written. A definition that is not JSON is the same as nothing else.
func sameJSON(a, b string) bool {
	var va, vb any
	if json.Unmarshal([]byte(a), &va) != nil || json.Unmarshal([]byte(b), &vb) != nil {
		return a == b
	}

	ca, errA := json.Marshal(va, json.Deterministic(true))
	cb, errB := json.Marshal(vb, json.Deterministic(true))

	return errA == nil && errB == nil && string(ca) == string(cb)
}

// DeleteStateMachine deletes a state machine with its versions and aliases. A
// machine that does not exist is deleted already.
func (p *Provider) DeleteStateMachine(
	ctx context.Context, in *sfnapi.DeleteStateMachineInput,
) (*sfnapi.DeleteStateMachineOutput, error) {
	c, err := p.callOf(ctx)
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

	m := s.machines[arn]
	if m == nil {
		return &sfnapi.DeleteStateMachineOutput{}, nil
	}

	delete(s.machines, arn)

	for _, versionARN := range m.Published {
		delete(s.versions, versionARN)
	}

	maps.DeleteFunc(s.aliases, func(_ string, a *alias) bool { return a.MachineARN == arn })

	return &sfnapi.DeleteStateMachineOutput{}, nil
}

// ValidateStateMachineDefinition answers with what is wrong with a definition,
// without storing anything.
func (*Provider) ValidateStateMachineDefinition(
	_ context.Context, in *sfnapi.ValidateStateMachineDefinitionInput,
) (*sfnapi.ValidateStateMachineDefinitionOutput, error) {
	diags := asl.Validate(deref(in.Definition), asl.Options{Express: deref(in.Type) == typeExpress})

	out := &sfnapi.ValidateStateMachineDefinitionOutput{
		Result: new("OK"), Diagnostics: make([]sfnapi.ValidateStateMachineDefinitionDiagnostic, 0, len(diags)),
		Truncated: new(false),
	}

	if len(diags) > 0 {
		out.Result = new("FAIL")
	}

	for _, d := range diags {
		item := sfnapi.ValidateStateMachineDefinitionDiagnostic{
			Severity: new("ERROR"), Code: new(d.Code), Message: new(d.Message),
		}
		if d.Location != "" {
			item.Location = new(d.Location)
		}

		out.Diagnostics = append(out.Diagnostics, item)
	}

	return out, nil
}
