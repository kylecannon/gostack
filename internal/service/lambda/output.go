package lambda

import (
	"maps"
	"time"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// dateLayout is LocalStack's LAMBDA_DATE_FORMAT, "%Y-%m-%dT%H:%M:%S.%f+0000".
const dateLayout = "2006-01-02T15:04:05.000000+0000"

// lambdaDate formats t as LastModified.
func lambdaDate(t time.Time) string {
	return t.UTC().Format(dateLayout)
}

// arnForm picks the FunctionArn a configuration reports.
type arnForm int

const (
	// arnUnqualified is the function's ARN.
	arnUnqualified arnForm = iota
	// arnQualified ends in the version's qualifier.
	arnQualified
)

// outOptions are how a version is reported: map_config_out's arguments.
type outOptions struct {
	arn arnForm
	// alias, when set, ends the ARN in place of the version's qualifier.
	alias string
	// noUpdateStatus leaves out LastUpdateStatus and its reasons, as
	// CreateFunction's answer does.
	noUpdateStatus bool
	// list leaves out what a list operation does not report: the state, the
	// update status and RuntimeVersionConfig.
	list bool
}

// opt is a pointer to s, nil when s is empty: a field LocalStack leaves out
// when it holds None.
func opt(s string) *string {
	if s == "" {
		return nil
	}

	return &s
}

// out is the FunctionConfiguration of v, a version of the named function in
// account and region.
func (v *version) out(name, accountID, region string, o outOptions) *lambdaapi.FunctionConfiguration {
	arn := functionARN(name, accountID, region)

	switch {
	case o.alias != "":
		arn += ":" + o.alias
	case o.arn == arnQualified:
		arn += ":" + v.Qualifier
	default:
	}

	logging := v.Logging

	c := &lambdaapi.FunctionConfiguration{
		RevisionId:       new(v.RevisionID),
		FunctionName:     new(name),
		FunctionArn:      new(arn),
		LastModified:     new(v.LastModified),
		Version:          new(v.Qualifier),
		Description:      new(v.Description),
		Role:             new(v.Role),
		Timeout:          new(v.Timeout),
		Runtime:          opt(v.Runtime),
		Handler:          opt(v.Handler),
		MemorySize:       new(v.MemorySize),
		PackageType:      new(v.PackageType),
		TracingConfig:    &lambdaapi.TracingConfigResponse{Mode: new(v.TracingMode)},
		EphemeralStorage: &lambdaapi.EphemeralStorage{Size: new(v.Ephemeral)},
		SnapStart:        new(v.SnapStart),
		LoggingConfig:    &logging,
	}

	if !o.list {
		if v.RuntimeARN != "" {
			c.RuntimeVersionConfig = &lambdaapi.RuntimeVersionConfig{RuntimeVersionArn: new(v.RuntimeARN)}
		}

		v.Status.fillState(c)

		if !o.noUpdateStatus {
			v.Status.fillUpdate(c)
		}
	}

	v.fillOptional(c)

	return c
}

// fillOptional sets the fields of c that LocalStack leaves out when v has
// none of them.
func (v *version) fillOptional(c *lambdaapi.FunctionConfiguration) {
	if len(v.Architectures) > 0 {
		c.Architectures = v.Architectures
	}

	if v.DeadLetterARN != "" {
		c.DeadLetterConfig = &lambdaapi.DeadLetterConfig{TargetArn: new(v.DeadLetterARN)}
	}

	if v.Environment != nil {
		c.Environment = &lambdaapi.EnvironmentResponse{Variables: maps.Clone(v.Environment)}
	}

	for _, ref := range v.Layers {
		c.Layers = append(c.Layers, lambdaapi.Layer{Arn: new(ref.ARN), CodeSize: new(ref.Code.Size)})
	}

	if ic := v.ImageConfig; ic != nil && (len(ic.Command) > 0 || len(ic.EntryPoint) > 0 || ic.WorkingDirectory != nil) {
		shown := &lambdaapi.ImageConfig{Command: ic.Command, EntryPoint: ic.EntryPoint}
		if ic.WorkingDirectory != nil && *ic.WorkingDirectory != "" {
			shown.WorkingDirectory = ic.WorkingDirectory
		}

		c.ImageConfigResponse = &lambdaapi.ImageConfigResponse{ImageConfig: shown}
	}

	switch {
	case v.Code != nil:
		c.CodeSize = new(v.Code.Size)
		c.CodeSha256 = new(v.Code.Sha256)
	case v.Image != nil:
		c.CodeSize = new(int64(0))
		c.CodeSha256 = new(v.Image.Sha256)
	default:
	}
}

// fillState sets the state of c.
func (s *status) fillState(c *lambdaapi.FunctionConfiguration) {
	c.State = opt(s.State)
	c.StateReason = opt(s.StateReason)
	c.StateReasonCode = opt(s.StateReasonCode)
}

// fillUpdate sets the update status of c.
func (s *status) fillUpdate(c *lambdaapi.FunctionConfiguration) {
	c.LastUpdateStatus = opt(s.LastUpdate)
	c.LastUpdateStatusReason = opt(s.LastUpdateReason)
	c.LastUpdateStatusReasonCode = opt(s.LastUpdateReasonCode)
}

// out is the AliasConfiguration of a, an alias of the named function.
func (a *alias) out(name, accountID, region string) *lambdaapi.AliasConfiguration {
	c := &lambdaapi.AliasConfiguration{
		AliasArn:        new(functionARN(name, accountID, region) + ":" + a.Name),
		Name:            new(a.Name),
		FunctionVersion: new(a.FunctionVersion),
		Description:     new(a.Description),
		RevisionId:      new(a.RevisionID),
	}

	if len(a.Weights) > 0 {
		c.RoutingConfig = &lambdaapi.AliasRoutingConfiguration{AdditionalVersionWeights: maps.Clone(a.Weights)}
	}

	return c
}

// atMost50 caps a MaxItems at 50: ListFunctions and ListVersionsByFunction
// return at most 50 items in a response even when MaxItems is higher, as the
// model documents both members.
func atMost50(maxItems *int32) *int32 {
	const most int32 = 50

	if maxItems != nil && *maxItems > most {
		fifty := most

		return &fifty
	}

	return maxItems
}

// page is one page of items, LocalStack's PaginatedList.get_page: the page
// starts at the item whose token is marker (at the first when none is), holds
// maxItems (50 when unset) and the next page starts at the token returned,
// nil when this is the last.
func page[T any](items []T, token func(T) string, marker *string, maxItems *int32) ([]T, *string) {
	size := 50
	if maxItems != nil {
		size = int(*maxItems)
	}

	if len(items) <= size && marker == nil {
		return items, nil
	}

	start := 0

	if marker != nil {
		for i, item := range items {
			if token(item) == *marker {
				start = i

				break
			}
		}
	}

	end := min(start+size, len(items))

	var next *string
	if start+size < len(items) {
		next = new(token(items[start+size]))
	}

	return items[start:end], next
}
