package lambda

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"maps"
	"slices"
	"strings"

	"github.com/kylecannon/gostack/internal/account"
	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/eventpattern"
	"github.com/kylecannon/gostack/internal/protocol"
)

// The states of an event source mapping and the reasons it reports, as
// LocalStack's EsmState and EsmStateReason name them.
const (
	mappingCreating  = "Creating"
	mappingEnabling  = "Enabling"
	mappingEnabled   = "Enabled"
	mappingDisabling = "Disabling"
	mappingDisabled  = "Disabled"
	mappingUpdating  = "Updating"
	mappingDeleting  = "Deleting"

	reasonUserAction    = "User action"
	reasonUserInitiated = "USER_INITIATED"
	noRecordsProcessed  = "No records processed"

	mappingNotFound = "The resource you requested does not exist."
)

// The event sources, as the service of their ARN names them.
const (
	sourceSQS      = "sqs"
	sourceDynamoDB = "dynamodb"
	sourceKinesis  = "kinesis"
)

// mapping is an event source mapping: its configuration as Lambda reports
// it, whether it is enabled, and its tags. Its fields are the snapshot's.
type mapping struct {
	Config  *lambdaapi.EventSourceMappingConfiguration `json:"config"`
	Enabled bool                                       `json:"enabled"`
	Tags    map[string]string                          `json:"tags,omitempty"`
	// Seq orders the mappings of a State as they were created.
	Seq uint64 `json:"seq"`

	// poll is the poller of the mapping while it is enabled, nil otherwise.
	// It is not saved: a restored enabled mapping gets a new one.
	poll *poller
	// rev counts the updates that replaced Config, so an update finds out
	// that another replaced it while it validated outside the lock. It is
	// not saved.
	rev uint64
}

// uuid is the mapping's UUID.
func (m *mapping) uuid() string {
	return str(m.Config.UUID)
}

// out is a copy of the mapping's configuration to answer with.
func (m *mapping) out() *lambdaapi.EventSourceMappingConfiguration {
	return cloneConfig(m.Config)
}

// cloneConfig copies a configuration deeply, through its json form.
func cloneConfig(c *lambdaapi.EventSourceMappingConfiguration) *lambdaapi.EventSourceMappingConfiguration {
	out := &lambdaapi.EventSourceMappingConfiguration{}

	raw, err := json.Marshal(c)
	if err == nil {
		err = json.Unmarshal(raw, out)
	}

	if err != nil {
		cp := *c

		return &cp
	}

	return out
}

// sourceService is the service an event source ARN names, as LocalStack's
// extract_service_from_arn reads it.
func sourceService(arn string) string {
	parts := strings.SplitN(arn, ":", arnParts)
	if len(parts) < 3 { //nolint:mnd // arn:partition:service
		return ""
	}

	return parts[2]
}

// mappingARN is the ARN of the mapping uuid.
func mappingARN(uuid, accountID, region string) string {
	return "arn:" + account.Partition(region) + ":lambda:" + region + ":" + accountID +
		":event-source-mapping:" + uuid
}

// The batch sizes Lambda takes from each event source: the default and the
// largest. A FIFO queue's ARN names sqs, so it takes a standard queue's.
var batchSizes = map[string][2]int32{
	sourceKinesis:  {100, 10_000},
	sourceDynamoDB: {100, 10_000},
	sourceSQS:      {10, 10_000},
}

// The starting positions of a stream.
var (
	kinesisPositions  = map[string]bool{"LATEST": true, "AT_TIMESTAMP": true, "TRIM_HORIZON": true}
	dynamoDBPositions = map[string]bool{"LATEST": true, "TRIM_HORIZON": true}
)

// largestUnbatchedSQS is the largest batch an SQS mapping takes with no
// batching window.
const largestUnbatchedSQS = 10

// checkMapping checks a mapping's configuration as LocalStack's
// validate_event_source_mapping does before it looks up the function, and
// sets its BatchSize when it has none.
func checkMapping(c *lambdaapi.EventSourceMappingConfiguration) error {
	if c.DestinationConfig != nil && c.DestinationConfig.OnSuccess != nil {
		return invalidParameter("Unsupported DestinationConfig parameter for given event source mapping type.")
	}

	if c.SelfManagedEventSource != nil && len(c.SourceAccessConfigurations) == 0 {
		return invalidParameter("Required 'sourceAccessConfigurations' parameter is missing.")
	}

	if c.EventSourceArn == nil {
		return invalidParameter("Unrecognized event source.")
	}

	service := sourceService(*c.EventSourceArn)

	if sizes, ok := batchSizes[service]; ok {
		if c.BatchSize == nil {
			c.BatchSize = new(sizes[0])
		}

		if *c.BatchSize < 1 || *c.BatchSize > sizes[1] {
			return invalidParameter("out of bounds todo")
		}
	}

	err := checkStartingPosition(c, service)
	if err != nil {
		return err
	}

	if service == sourceSQS && c.BatchSize != nil && *c.BatchSize > largestUnbatchedSQS &&
		(c.MaximumBatchingWindowInSeconds == nil || *c.MaximumBatchingWindowInSeconds == 0) {
		return invalidParameter("Maximum batch window in seconds must be greater than 0 if maximum batch size " +
			"is greater than 10")
	}

	if c.FilterCriteria != nil {
		for _, f := range c.FilterCriteria.Filters {
			if f.Pattern == nil || *f.Pattern == "" || !eventpattern.Valid(*f.Pattern) {
				return invalidParameter("Invalid filter pattern definition.")
			}
		}
	}

	return nil
}

// checkStartingPosition checks the StartingPosition of a stream's mapping.
func checkStartingPosition(c *lambdaapi.EventSourceMappingConfiguration, service string) error {
	if service != sourceDynamoDB && service != sourceKinesis {
		return nil
	}

	position := str(c.StartingPosition)

	switch {
	case position == "":
		return invalidParameter("1 validation error detected: Value null at 'startingPosition' failed to satisfy " +
			"constraint: Member must not be null.")
	case !kinesisPositions[position]:
		return validation("1 validation error detected: Value '" + position + "' at 'startingPosition' failed to " +
			"satisfy constraint: Member must satisfy enum value set: [LATEST, AT_TIMESTAMP, TRIM_HORIZON]")
	case service == sourceDynamoDB && !dynamoDBPositions[position]:
		return invalidParameter("Unsupported starting position for arn type: " + str(c.EventSourceArn))
	default:
		return nil
	}
}

// mappedFunction is the ARN of the function a mapping invokes: qualified
// when its name is, unqualified otherwise. The function, and the alias or
// version its qualifier names, must exist.
func (p *Provider) mappedFunction(c call, nameOrARN string) (string, error) {
	loc := locate(nameOrARN)
	accountID, region := cmp.Or(loc.account, c.account), cmp.Or(loc.region, c.region)

	s := p.stateAt(accountID, region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	fn := s.functions[loc.name]
	if loc.name == "" || fn == nil {
		return "", invalidParameter("Function does not exist")
	}

	switch q := loc.qualifier; {
	case q == "":
		return functionARN(loc.name, accountID, region), nil
	case isVersion(q) && fn.Versions[q] == nil, isAlias(q) && fn.Aliases[q] == nil:
		return "", invalidParameter("Function does not exist")
	default:
		return qualifiedARN(loc.name, q, accountID, region), nil
	}
}

// duplicate is the error for a mapping of the same source and function as
// the mapping m, or nil when m is not one. The caller holds the State's lock.
func duplicate(s *State, c *lambdaapi.EventSourceMappingConfiguration, name string) error {
	for _, m := range s.orderedMappings() {
		if str(m.Config.FunctionArn) != str(c.FunctionArn) || str(m.Config.EventSourceArn) != str(c.EventSourceArn) {
			continue
		}

		source := str(m.Config.EventSourceArn)
		if sourceService(source) == sourceSQS {
			return conflict(`An event source mapping with SQS arn (" ` + source + ` ") and function (" ` + name +
				` ") already exists. Please update or delete the existing mapping with UUID ` + m.uuid())
		}

		return conflict(`The event source arn (" ` + source + ` ") and function (" ` + name + ` ") provided ` +
			`mapping already exists. Please update or delete the existing mapping with UUID ` + m.uuid())
	}

	return nil
}

// withDefaults gives a new mapping's configuration LocalStack's defaults for
// its source, as EsmConfigFactory does.
func withDefaults(c *lambdaapi.EventSourceMappingConfiguration, service string) {
	if c.StateTransitionReason == nil {
		c.StateTransitionReason = new(reasonUserAction)
	}

	switch service {
	case sourceSQS:
		c.StateTransitionReason = new(reasonUserInitiated)
		c.BatchSize = cmp.Or(c.BatchSize, new(int32(largestUnbatchedSQS)))
		c.MaximumBatchingWindowInSeconds = cmp.Or(c.MaximumBatchingWindowInSeconds, new(int32(0)))
	case sourceDynamoDB, sourceKinesis:
		c.BatchSize = cmp.Or(c.BatchSize, new(batchSizes[service][0]))

		if c.DestinationConfig == nil {
			c.DestinationConfig = &lambdaapi.DestinationConfig{}
		}

		if c.DestinationConfig.OnFailure == nil {
			c.DestinationConfig.OnFailure = &lambdaapi.OnFailure{}
		}

		c.BisectBatchOnFunctionError = cmp.Or(c.BisectBatchOnFunctionError, new(false))
		c.MaximumBatchingWindowInSeconds = cmp.Or(c.MaximumBatchingWindowInSeconds, new(int32(0)))
		c.MaximumRecordAgeInSeconds = cmp.Or(c.MaximumRecordAgeInSeconds, new(int32(-1)))
		c.MaximumRetryAttempts = cmp.Or(c.MaximumRetryAttempts, new(int32(-1)))
		c.ParallelizationFactor = cmp.Or(c.ParallelizationFactor, new(int32(1)))
		c.StartingPosition = cmp.Or(c.StartingPosition, new("TRIM_HORIZON"))
		c.TumblingWindowInSeconds = cmp.Or(c.TumblingWindowInSeconds, new(int32(0)))
		c.LastProcessingResult = cmp.Or(c.LastProcessingResult, new(noRecordsProcessed))
	default:
	}

	if c.FunctionResponseTypes == nil {
		c.FunctionResponseTypes = []string{}
	}

	if c.FilterCriteria != nil && len(c.FilterCriteria.Filters) == 0 {
		c.FilterCriteria = nil
	}
}

// CreateEventSourceMapping maps an event source to a function. An enabled
// mapping's poller starts at once; the answer reports it Creating.
func (p *Provider) CreateEventSourceMapping(
	ctx context.Context, in *lambdaapi.CreateEventSourceMappingInput,
) (*lambdaapi.EventSourceMappingConfiguration, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	cfg := &lambdaapi.EventSourceMappingConfiguration{}

	err = convert(in, cfg)
	if err != nil {
		return nil, err
	}

	fnARN, err := p.validateMapping(ctx, c, cfg, str(in.FunctionName))
	if err != nil {
		return nil, err
	}

	if len(in.Tags) > tagLimit {
		return nil, invalidParameter("Number of tags exceeds resource tag limit.")
	}

	enabled := in.Enabled == nil || *in.Enabled
	uuid := newRevision()

	cfg.UUID, cfg.FunctionArn = new(uuid), new(fnARN)
	cfg.EventSourceMappingArn = new(mappingARN(uuid, c.account, c.region))
	cfg.LastModified = &protocol.Time{Time: p.now()}
	withDefaults(cfg, sourceService(str(cfg.EventSourceArn)))

	cfg.State = new(mappingCreating)
	if !enabled {
		cfg.State = new(mappingDisabled)
	}

	s := p.stateAt(c.account, c.region)

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	err = duplicate(s, cfg, locate(str(in.FunctionName)).name)
	if err != nil {
		return nil, err
	}

	m := &mapping{Config: cfg, Enabled: enabled, Tags: maps.Clone(in.Tags), Seq: s.next()}
	out := m.out()

	s.mappings[uuid] = m

	if enabled {
		p.arm(s, c.account, c.region, m) //nolint:contextcheck // a poller outlives the call that arms it
	}

	return out, nil
}

// validateMapping checks a mapping's configuration, its function and its
// source in LocalStack's order, and returns the function's ARN.
func (p *Provider) validateMapping(
	ctx context.Context, c call, cfg *lambdaapi.EventSourceMappingConfiguration, functionName string,
) (string, error) {
	err := checkMapping(cfg)
	if err != nil {
		return "", err
	}

	fnARN, err := p.mappedFunction(c, functionName)
	if err != nil {
		return "", err
	}

	err = p.checkSource(ctx, c, str(cfg.EventSourceArn))
	if err != nil {
		return "", err
	}

	return fnARN, nil
}

// convert copies the members of from that to has, by their json names.
func convert(from, to any) error {
	raw, err := json.Marshal(from)
	if err == nil {
		err = json.Unmarshal(raw, to)
	}

	if err != nil {
		return serviceError("Internal error: " + err.Error())
	}

	return nil
}

// GetEventSourceMapping answers a mapping.
func (p *Provider) GetEventSourceMapping(
	ctx context.Context, in *lambdaapi.GetEventSourceMappingInput,
) (*lambdaapi.EventSourceMappingConfiguration, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := p.stateAt(c.account, c.region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	m := s.mappings[str(in.UUID)]
	if m == nil {
		return nil, notFound(mappingNotFound)
	}

	return m.out(), nil
}

// ListEventSourceMappings answers the mappings of a source, of a function, or
// all of them, a page at a time in the order they were created.
func (p *Provider) ListEventSourceMappings(
	ctx context.Context, in *lambdaapi.ListEventSourceMappingsInput,
) (*lambdaapi.ListEventSourceMappingsOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := p.stateAt(c.account, c.region)

	s.mu.RLock()

	all := []lambdaapi.EventSourceMappingConfiguration{}

	for _, m := range s.orderedMappings() {
		if in.EventSourceArn != nil && *in.EventSourceArn != "" && str(m.Config.EventSourceArn) != *in.EventSourceArn {
			continue
		}

		if in.FunctionName != nil && !strings.Contains(str(m.Config.FunctionArn), *in.FunctionName) {
			continue
		}

		all = append(all, *m.out())
	}

	s.mu.RUnlock()

	items, next := page(all, func(m lambdaapi.EventSourceMappingConfiguration) string { return str(m.UUID) },
		in.Marker, in.MaxItems)

	return &lambdaapi.ListEventSourceMappingsOutput{EventSourceMappings: items, NextMarker: next}, nil
}

// UpdateEventSourceMapping replaces the members of a mapping the call gives
// and starts its poller again, or stops it when the call disables it. The
// answer reports the state the mapping is passing through.
func (p *Provider) UpdateEventSourceMapping(
	ctx context.Context, in *lambdaapi.UpdateEventSourceMappingInput,
) (*lambdaapi.EventSourceMappingConfiguration, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	uuid := str(in.UUID)
	s := p.stateAt(c.account, c.region)

	// The update is validated outside the lock, since validation calls the
	// source's service; it starts again when another update replaced the
	// configuration meanwhile, so neither loses the other's members.
	for {
		out, done, err := p.updateMapping(ctx, c, s, uuid, in)
		if done || err != nil {
			return out, err
		}
	}
}

// updateMapping is one pass of UpdateEventSourceMapping: it overlays and
// validates the update on the configuration it reads, then applies it unless
// another update replaced that configuration first, when it reports not
// done.
func (p *Provider) updateMapping(
	ctx context.Context, c call, s *State, uuid string, in *lambdaapi.UpdateEventSourceMappingInput,
) (*lambdaapi.EventSourceMappingConfiguration, bool, error) {
	base, rev := s.mappingConfig(uuid)
	if base == nil {
		return nil, true, notFound(mappingNotFound)
	}

	cfg, err := overlay(base, in)
	if err != nil {
		return nil, true, err
	}

	fnARN, err := p.validateMapping(ctx, c, cfg, cmp.Or(str(in.FunctionName), str(base.FunctionArn)))
	if err != nil {
		return nil, true, err
	}

	cfg.FunctionArn = new(fnARN)

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	m := s.mappings[uuid]
	if m == nil {
		return nil, true, notFound(mappingNotFound)
	}

	if m.rev != rev {
		return nil, false, nil
	}

	m.rev++

	state := passing(m, in.Enabled)

	p.disarm(m)

	m.Config = cfg
	m.Config.State = new(state)

	out := m.out()

	if m.Enabled {
		p.arm(s, c.account, c.region, m) //nolint:contextcheck // a poller outlives the call that arms it
	} else {
		m.Config.State = new(mappingDisabled)
	}

	return out, true, nil
}

// mappingConfig is a copy of the configuration of the mapping uuid, nil when
// there is none, and the count of updates that replaced it.
func (s *State) mappingConfig(uuid string) (*lambdaapi.EventSourceMappingConfiguration, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	m := s.mappings[uuid]
	if uuid == "" || m == nil {
		return nil, 0
	}

	return m.out(), m.rev
}

// passing is the state an update leaves m passing through, as LocalStack's
// update_event_source_mapping sets it, and takes enabled, when given, as
// m's. The caller holds the State's lock for writing.
func passing(m *mapping, enabled *bool) string {
	if enabled == nil {
		return mappingUpdating
	}

	state := str(m.Config.State)

	switch {
	case *enabled && state != mappingEnabled:
		state = mappingEnabling
	case !*enabled && state == mappingEnabled:
		state = mappingDisabling
	default:
	}

	m.Enabled = *enabled

	return state
}

// overlay is the configuration base with the members the update gives in
// place of its own, as LocalStack's dict union replaces each top-level key.
func overlay(
	base *lambdaapi.EventSourceMappingConfiguration, in *lambdaapi.UpdateEventSourceMappingInput,
) (*lambdaapi.EventSourceMappingConfiguration, error) {
	given := *in
	given.UUID, given.FunctionName, given.Enabled = nil, nil, nil

	var merged, changes map[string]jsontext.Value

	err := convert(base, &merged)
	if err != nil {
		return nil, err
	}

	err = convert(&given, &changes)
	if err != nil {
		return nil, err
	}

	maps.Copy(merged, changes)

	out := &lambdaapi.EventSourceMappingConfiguration{}

	err = convert(merged, out)
	if err != nil {
		return nil, err
	}

	return out, nil
}

// DeleteEventSourceMapping stops a mapping's poller and removes it with its
// tags. The answer reports it Deleting.
func (p *Provider) DeleteEventSourceMapping(
	ctx context.Context, in *lambdaapi.DeleteEventSourceMappingInput,
) (*lambdaapi.EventSourceMappingConfiguration, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	s := p.stateAt(c.account, c.region)

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	m := s.mappings[str(in.UUID)]
	if m == nil {
		return nil, notFound(mappingNotFound)
	}

	p.disarm(m)
	delete(s.mappings, m.uuid())

	out := m.out()
	out.State = new(mappingDeleting)

	return out, nil
}

// orderedMappings is the State's mappings in the order they were created.
// The caller holds the lock.
func (s *State) orderedMappings() []*mapping {
	out := slices.Collect(maps.Values(s.mappings))
	slices.SortFunc(out, func(a, b *mapping) int { return cmp.Compare(a.Seq, b.Seq) })

	return out
}
