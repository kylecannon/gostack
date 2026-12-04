package logs

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	logsapi "github.com/kylecannon/gostack/internal/api/logs"
)

const (
	// maxNameLength is the longest group or stream name.
	maxNameLength = 512
	// describeLimit is how many groups or streams a describe returns by
	// default.
	describeLimit = 50
	// listLimit is how many groups ListLogGroups returns by default.
	listLimit = 50

	groupNamePattern  = `[\.\-_/#A-Za-z0-9]+`
	streamNamePattern = `[^:*]*`
)

var (
	groupNameRE  = regexp.MustCompile(`^` + groupNamePattern + `$`)
	streamNameRE = regexp.MustCompile(`^` + streamNamePattern + `$`)

	errNameTooLong = logsapi.NewInvalidParameterException(
		"Invalid LogGroup or LogStream, both must have length less than or equal to 512.")
	errGroupExists = logsapi.NewResourceAlreadyExistsException("The specified log group already exists")
)

// retentionDays are the values PutRetentionPolicy takes, in the order AWS
// lists them.
var retentionDays = []int32{
	1, 3, 5, 7, 14, 30, 60, 90, 120, 150, 180, 365, 400, 545, 731, 1096, 1827, 2192, 2557, 2922, 3288, 3653,
}

// checkGroupName is the check AWS makes of a new group's name.
func checkGroupName(name *string) error {
	switch {
	case name == nil:
		return missing("logGroupName")
	case *name == "":
		return tooShort("logGroupName")
	case len(*name) > maxNameLength:
		return errNameTooLong
	case !groupNameRE.MatchString(*name):
		return invalid("logGroupName", *name, "Member must satisfy regular expression pattern: "+groupNamePattern)
	}

	return nil
}

// CreateLogGroup creates an empty group.
func (p *Provider) CreateLogGroup(
	ctx context.Context, in *logsapi.CreateLogGroupInput,
) (*logsapi.CreateLogGroupOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkGroupName(in.LogGroupName)
	if err != nil {
		return nil, err
	}

	err = refuseEmpty("tags", maps.Keys(in.Tags))
	if err != nil {
		return nil, err
	}

	class := classStandard
	if in.LogGroupClass != nil {
		class = *in.LogGroupClass
	}

	g := &group{
		name: *in.LogGroupName, created: p.millis(), kmsKeyID: in.KmsKeyId, class: class,
		tags: maps.Clone(in.Tags), streams: map[string]*stream{},
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	if c.state.groups[g.name] != nil {
		return nil, errGroupExists
	}

	c.state.groups[g.name] = g

	return &logsapi.CreateLogGroupOutput{}, nil
}

// DeleteLogGroup removes a group with its streams, events and tags.
func (p *Provider) DeleteLogGroup(
	ctx context.Context, in *logsapi.DeleteLogGroupInput,
) (*logsapi.DeleteLogGroupOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = in.Validate()
	if err != nil {
		return nil, err
	}

	if in.LogGroupName == nil {
		return nil, missing("logGroupName")
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	_, err = c.state.lookupGroup(*in.LogGroupName)
	if err != nil {
		return nil, err
	}

	delete(c.state.groups, *in.LogGroupName)

	return &logsapi.DeleteLogGroupOutput{}, nil
}

// describeGroup is a group as DescribeLogGroups writes it. The caller holds the
// State's lock.
func (c *call) describeGroup(g *group) logsapi.LogGroup {
	arn := groupARN(c.account, c.region, g.name)

	return logsapi.LogGroup{
		LogGroupName:      new(g.name),
		CreationTime:      new(g.created),
		RetentionInDays:   g.retention,
		MetricFilterCount: new(int32(0)),
		Arn:               new(arn + ":*"),
		StoredBytes:       new(g.storedBytes()),
		KmsKeyId:          g.kmsKeyID,
		LogGroupClass:     new(g.class),
		LogGroupArn:       new(arn),
	}
}

// sortedGroups returns the State's groups that keep accepts, by name, after
// the name token when it is set. The caller holds the State's lock.
func (s *State) sortedGroups(token *string, keep func(g *group) bool) []*group {
	names := slices.Sorted(maps.Keys(s.groups))

	if token != nil {
		at, found := slices.BinarySearch(names, *token)
		if found {
			at++
		}

		names = names[at:]
	}

	groups := make([]*group, 0, len(names))

	for _, name := range names {
		if g := s.groups[name]; keep(g) {
			groups = append(groups, g)
		}
	}

	return groups
}

// page cuts items to limit, and returns the token of the next page: the name
// of the last item kept, when any were cut.
func page[T any](items []T, limit int, name func(T) string) ([]T, *string) {
	if len(items) <= limit {
		return items, nil
	}

	items = items[:limit]

	return items, new(name(items[limit-1]))
}

// DescribeLogGroups lists the groups by name, filtered by a name prefix, a
// case-sensitive substring of the name, a class or a list of names and ARNs.
func (p *Provider) DescribeLogGroups(
	ctx context.Context, in *logsapi.DescribeLogGroupsInput,
) (*logsapi.DescribeLogGroupsOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = in.Validate()
	if err != nil {
		return nil, err
	}

	err = refuseEmpty("logGroupIdentifiers", slices.Values(in.LogGroupIdentifiers))
	if err != nil {
		return nil, err
	}

	prefix, pattern := deref(in.LogGroupNamePrefix), deref(in.LogGroupNamePattern)
	if prefix != "" && pattern != "" {
		return nil, logsapi.NewInvalidParameterException(
			"LogGroup name prefix and LogGroup name pattern are mutually exclusive parameters.")
	}

	var identified map[string]bool

	if len(in.LogGroupIdentifiers) > 0 {
		identified = make(map[string]bool, len(in.LogGroupIdentifiers))

		for _, id := range in.LogGroupIdentifiers {
			if ref, ok := groupFromARN(id); ok {
				id = ref.name
			}

			identified[id] = true
		}
	}

	limit := describeLimit
	if in.Limit != nil {
		limit = int(*in.Limit)
	}

	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	groups := c.state.sortedGroups(in.NextToken, func(g *group) bool {
		return strings.HasPrefix(g.name, prefix) && strings.Contains(g.name, pattern) &&
			(in.LogGroupClass == nil || g.class == *in.LogGroupClass) && (identified == nil || identified[g.name])
	})

	groups, next := page(groups, limit, func(g *group) string { return g.name })

	out := &logsapi.DescribeLogGroupsOutput{LogGroups: make([]logsapi.LogGroup, 0, len(groups)), NextToken: next}
	for _, g := range groups {
		out.LogGroups = append(out.LogGroups, c.describeGroup(g))
	}

	return out, nil
}

// ListLogGroups lists the groups by name, filtered by a case-sensitive
// substring of the name and a class.
func (p *Provider) ListLogGroups(
	ctx context.Context, in *logsapi.ListLogGroupsInput,
) (*logsapi.ListLogGroupsOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	pattern := deref(in.LogGroupNamePattern)

	limit := listLimit
	if in.Limit != nil {
		limit = int(*in.Limit)
	}

	c.state.mu.RLock()
	defer c.state.mu.RUnlock()

	groups := c.state.sortedGroups(in.NextToken, func(g *group) bool {
		return strings.Contains(g.name, pattern) && (in.LogGroupClass == nil || g.class == *in.LogGroupClass)
	})

	groups, next := page(groups, max(limit, 1), func(g *group) string { return g.name })

	out := &logsapi.ListLogGroupsOutput{LogGroups: make([]logsapi.LogGroupSummary, 0, len(groups)), NextToken: next}
	for _, g := range groups {
		out.LogGroups = append(out.LogGroups, logsapi.LogGroupSummary{
			LogGroupName:  new(g.name),
			LogGroupArn:   new(groupARN(c.account, c.region, g.name)),
			LogGroupClass: new(g.class),
		})
	}

	return out, nil
}

// PutRetentionPolicy sets how many days a group's events are kept. PutLogEvents
// leaves out an event older than that and reports it in
// expiredLogEventEndIndex; an event already stored stays.
func (p *Provider) PutRetentionPolicy(
	ctx context.Context, in *logsapi.PutRetentionPolicyInput,
) (*logsapi.PutRetentionPolicyOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = in.Validate()
	if err != nil {
		return nil, err
	}

	switch {
	case in.LogGroupName == nil:
		return nil, missing("logGroupName")
	case in.RetentionInDays == nil:
		return nil, missing("retentionInDays")
	case !slices.Contains(retentionDays, *in.RetentionInDays):
		values := make([]string, len(retentionDays))
		for i, d := range retentionDays {
			values[i] = strconv.Itoa(int(d))
		}

		return nil, invalid("retentionInDays", strconv.Itoa(int(*in.RetentionInDays)),
			"Member must satisfy enum value set: ["+strings.Join(values, ", ")+"]")
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	g, err := c.state.lookupGroup(*in.LogGroupName)
	if err != nil {
		return nil, err
	}

	g.retention = new(*in.RetentionInDays)

	return &logsapi.PutRetentionPolicyOutput{}, nil
}

// DeleteRetentionPolicy makes a group keep its events forever again.
func (p *Provider) DeleteRetentionPolicy(
	ctx context.Context, in *logsapi.DeleteRetentionPolicyInput,
) (*logsapi.DeleteRetentionPolicyOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = in.Validate()
	if err != nil {
		return nil, err
	}

	if in.LogGroupName == nil {
		return nil, missing("logGroupName")
	}

	c.state.mu.Lock()
	defer c.state.mu.Unlock()

	g, err := c.state.lookupGroup(*in.LogGroupName)
	if err != nil {
		return nil, err
	}

	g.retention = nil

	return &logsapi.DeleteRetentionPolicyOutput{}, nil
}
