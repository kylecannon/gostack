package ses

import (
	"context"
	"slices"

	api "github.com/kylecannon/gostack/internal/api/ses"
)

// attributeEventDestinations is the ConfigurationSetAttributeNames value that
// asks DescribeConfigurationSet for the event destinations.
const attributeEventDestinations = "eventDestinations"

// errNoConfigSet is LocalStack's answer for a configuration set that does not
// exist.
func errNoConfigSet(name string) error {
	return api.NewConfigurationSetDoesNotExistException("Configuration set <" + name + "> does not exist.")
}

// CreateConfigurationSet adds a configuration set.
func (p *Provider) CreateConfigurationSet(
	ctx context.Context, in *api.CreateConfigurationSetInput,
) (*api.CreateConfigurationSetOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	var name string
	if in.ConfigurationSet != nil {
		name = deref(in.ConfigurationSet.Name)
	}

	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.configSets[name]; ok {
		return nil, api.NewConfigurationSetAlreadyExistsException("Configuration set <" + name + "> already exists")
	}

	s.configSets[name] = &configSet{Name: name}
	s.configOrder = append(s.configOrder, name)

	return &api.CreateConfigurationSetOutput{}, nil
}

// DescribeConfigurationSet answers a configuration set, with its event
// destinations when ConfigurationSetAttributeNames asks for them.
func (p *Provider) DescribeConfigurationSet(
	ctx context.Context, in *api.DescribeConfigurationSetInput,
) (*api.DescribeConfigurationSetOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name := deref(in.ConfigurationSetName)
	s := c.state

	s.mu.RLock()
	defer s.mu.RUnlock()

	cs, ok := s.configSets[name]
	if !ok {
		return nil, errNoConfigSet(name)
	}

	out := &api.DescribeConfigurationSetOutput{ConfigurationSet: &api.ConfigurationSet{Name: new(cs.Name)}}
	if slices.Contains(in.ConfigurationSetAttributeNames, attributeEventDestinations) {
		out.EventDestinations = slices.Clone(cs.Destinations)
	}

	if cs.Reputation != nil {
		out.ReputationOptions = &api.ReputationOptions{ReputationMetricsEnabled: new(*cs.Reputation)}
	}

	return out, nil
}

// ListConfigurationSets lists every configuration set in the order they were
// made, in one page.
func (p *Provider) ListConfigurationSets(
	ctx context.Context, _ *api.ListConfigurationSetsInput,
) (*api.ListConfigurationSetsOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := c.state

	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]api.ConfigurationSet, 0, len(s.configOrder))
	for _, name := range s.configOrder {
		out = append(out, api.ConfigurationSet{Name: new(name)})
	}

	return &api.ListConfigurationSetsOutput{ConfigurationSets: out}, nil
}

// DeleteConfigurationSet removes a configuration set and its event
// destinations.
func (p *Provider) DeleteConfigurationSet(
	ctx context.Context, in *api.DeleteConfigurationSetInput,
) (*api.DeleteConfigurationSetOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name := deref(in.ConfigurationSetName)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.configSets[name]; !ok {
		return nil, errNoConfigSet(name)
	}

	s.removeConfigSet(name)

	return &api.DeleteConfigurationSetOutput{}, nil
}

// CreateConfigurationSetEventDestination adds an event destination, with
// LocalStack's steps in its order: an SNS destination's topic is checked and
// sent the validation message first, then the configuration set and the name
// are checked.
func (p *Provider) CreateConfigurationSetEventDestination(
	ctx context.Context, in *api.CreateConfigurationSetEventDestinationInput,
) (*api.CreateConfigurationSetEventDestinationOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	var d api.EventDestination
	if in.EventDestination != nil {
		d = *in.EventDestination
	}

	if d.SNSDestination != nil && d.SNSDestination.TopicARN != nil {
		// No SES lock is held: the publish can come back to SES through an
		// email subscription of the topic.
		err := p.validateTopic(ctx, *d.SNSDestination.TopicARN)
		if err != nil {
			return nil, err
		}
	}

	name := deref(in.ConfigurationSetName)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	cs, ok := s.configSets[name]
	if !ok {
		return nil, errNoConfigSet(name)
	}

	if _, ok := cs.destination(deref(d.Name)); ok {
		return nil, api.NewEventDestinationAlreadyExistsException("Duplicate Event destination Name.")
	}

	cs.Destinations = append(cs.Destinations, d)

	return &api.CreateConfigurationSetEventDestinationOutput{}, nil
}

// UpdateConfigurationSetEventDestination replaces an event destination.
func (p *Provider) UpdateConfigurationSetEventDestination(
	ctx context.Context, in *api.UpdateConfigurationSetEventDestinationInput,
) (*api.UpdateConfigurationSetEventDestinationOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	var d api.EventDestination
	if in.EventDestination != nil {
		d = *in.EventDestination
	}

	name := deref(in.ConfigurationSetName)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	cs, ok := s.configSets[name]
	if !ok {
		return nil, errNoConfigSet(name)
	}

	i, ok := cs.destination(deref(d.Name))
	if !ok {
		return nil, api.NewEventDestinationDoesNotExistException("No EventDestination found for " + name)
	}

	cs.Destinations[i] = d

	return &api.UpdateConfigurationSetEventDestinationOutput{}, nil
}

// DeleteConfigurationSetEventDestination removes an event destination.
func (p *Provider) DeleteConfigurationSetEventDestination(
	ctx context.Context, in *api.DeleteConfigurationSetEventDestinationInput,
) (*api.DeleteConfigurationSetEventDestinationOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name := deref(in.ConfigurationSetName)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	cs, ok := s.configSets[name]
	if !ok {
		return nil, errNoConfigSet(name)
	}

	i, ok := cs.destination(deref(in.EventDestinationName))
	if !ok {
		return nil, api.NewEventDestinationDoesNotExistException("No EventDestination found for " + name)
	}

	cs.Destinations = slices.Delete(cs.Destinations, i, i+1)

	return &api.DeleteConfigurationSetEventDestinationOutput{}, nil
}

// UpdateConfigurationSetReputationMetricsEnabled sets whether a configuration
// set reports reputation metrics.
func (p *Provider) UpdateConfigurationSetReputationMetricsEnabled(
	ctx context.Context, in *api.UpdateConfigurationSetReputationMetricsEnabledInput,
) (*api.UpdateConfigurationSetReputationMetricsEnabledOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name := deref(in.ConfigurationSetName)
	s := c.state

	s.mu.Lock()
	defer s.mu.Unlock()

	cs, ok := s.configSets[name]
	if !ok {
		return nil, api.NewConfigurationSetDoesNotExistException("Configuration set <" + name + "> does not exist")
	}

	cs.Reputation = new(isTrue(in.Enabled))

	return &api.UpdateConfigurationSetReputationMetricsEnabledOutput{}, nil
}
