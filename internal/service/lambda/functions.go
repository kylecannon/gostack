package lambda

import (
	"context"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"

	"github.com/kylecannon/gostack/internal/account"
	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// Defaults of a new function, LocalStack's.
const (
	defaultMemory    = 128
	defaultTimeout   = 3
	defaultEphemeral = 512
	tracingPass      = "PassThrough"
	logText          = "Text"
	logJSON          = "JSON"
	logLevelInfo     = "INFO"
	tagLimit         = 50
	// runtimeVersion is the runtime id LocalStack reports for every runtime.
	runtimeVersion = "8eeff65f6809a3ce81507fe733fe09b835899b99481ba22fd75b5a7338290ec1"
)

// str is *s, "" when s is nil.
func str(s *string) string {
	if s == nil {
		return ""
	}

	return *s
}

// notFoundARN is "Function not found: <arn>".
func notFoundARN(arn string) error {
	return notFound("Function not found: " + arn)
}

// inProgress is the answer to an update of a version whose transition has not
// ended.
func inProgress(t target) error {
	return conflict("The operation cannot be performed at this time. An update is in progress for resource: " +
		functionARN(t.name, t.account, t.region))
}

// CreateFunction creates a function with its $LATEST version, Pending until
// its transition, and publishes version 1 with Publish.
func (p *Provider) CreateFunction(
	ctx context.Context, in *lambdaapi.CreateFunctionInput,
) (*lambdaapi.FunctionConfiguration, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	code := in.Code
	if code == nil {
		code = &lambdaapi.FunctionCode{}
	}

	if len(code.ZipFile) > zippedLimit {
		return nil, tooLarge("Zipped size must be smaller than " + strconv.Itoa(zippedLimit) + " bytes")
	}

	v := &version{
		Qualifier: latest, Description: str(in.Description), Role: str(in.Role), Timeout: defaultTimeout,
		Runtime: str(in.Runtime), MemorySize: defaultMemory, Handler: str(in.Handler), PackageType: packageZip,
		Architectures: []string{"x86_64"}, TracingMode: tracingPass, Ephemeral: defaultEphemeral,
	}

	var layerErr error
	if len(in.Layers) > 0 {
		_, layerErr = p.findLayers(in.Layers, c.account, c.region)
	}

	err = v.takeCreate(ctx, in, layerErr)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), nil)
	if err != nil {
		return nil, err
	}

	err = v.takeCreateChecked(in, t)
	if err != nil {
		return nil, err
	}

	if len(in.Tags) > tagLimit {
		return nil, invalidParameter("Number of tags exceeds resource tag limit.")
	}

	s := p.stateAt(c.account, c.region)

	if s.has(t.name) {
		return nil, exists(t.name)
	}

	err = p.createPackage(ctx, &c, v, code, in.ImageConfig)
	if err != nil {
		return nil, err
	}

	return p.insertFunction(s, t, v, in)
}

// createPackage stores the zip a CreateFunction names in v, or sets its image.
func (p *Provider) createPackage(
	ctx context.Context, c *call, v *version, code *lambdaapi.FunctionCode, config *lambdaapi.ImageConfig,
) error {
	if v.PackageType != packageImage {
		var err error

		v.Code, err = p.fetchCode(ctx, c, code.ZipFile, code.S3Bucket, code.S3Key, code.S3ObjectVersion,
			"A ZIP file or S3 bucket is required")

		return err
	}

	if str(code.ImageUri) == "" {
		return serviceError("An image is required when the package type is set to 'image'")
	}

	v.Image = imageCode(*code.ImageUri)
	v.ImageConfig = &lambdaapi.ImageConfig{}
	v.RuntimeARN = ""

	if config != nil {
		v.ImageConfig = &lambdaapi.ImageConfig{
			Command: config.Command, EntryPoint: config.EntryPoint, WorkingDirectory: config.WorkingDirectory,
		}
	}

	return nil
}

// takeCreate sets what a CreateFunction request sets of v that LocalStack
// checks before it reads the function's name. layerErr is what checking its
// layers found.
func (v *version) takeCreate(ctx context.Context, in *lambdaapi.CreateFunctionInput, layerErr error) error {
	err := checkArchitectures(in.Architectures)
	if err != nil {
		return err
	}

	if len(in.Architectures) > 0 {
		v.Architectures = in.Architectures
	}

	if in.Environment != nil && in.Environment.Variables != nil {
		err = checkEnvironment(ctx, in.Environment.Variables)
		if err != nil {
			return err
		}

		v.Environment = maps.Clone(in.Environment.Variables)
	}

	if layerErr != nil {
		return layerErr
	}

	err = checkRole(in.Role)
	if err != nil {
		return err
	}

	if in.PackageType != nil {
		v.PackageType = *in.PackageType
	}

	if v.PackageType == packageZip {
		return checkRuntime(in.Runtime)
	}

	return nil
}

// takeCreateChecked sets the rest of what a CreateFunction request sets of v,
// once the name t is checked.
func (v *version) takeCreateChecked(in *lambdaapi.CreateFunctionInput, t target) error {
	if in.SnapStart != nil {
		err := checkSnapStart(in.SnapStart, v.Runtime)
		if err != nil {
			return err
		}
	}

	err := checkPublishTo(in.PublishTo)
	if err != nil {
		return err
	}

	err = checkEphemeral(in.EphemeralStorage)
	if err != nil {
		return err
	}

	if in.Timeout != nil {
		v.Timeout = *in.Timeout
	}

	if in.MemorySize != nil {
		v.MemorySize = *in.MemorySize
	}

	if in.TracingConfig != nil && in.TracingConfig.Mode != nil {
		v.TracingMode = *in.TracingConfig.Mode
	}

	if in.EphemeralStorage != nil && in.EphemeralStorage.Size != nil {
		v.Ephemeral = *in.EphemeralStorage.Size
	}

	if in.DeadLetterConfig != nil {
		v.DeadLetterARN = str(in.DeadLetterConfig.TargetArn)
	}

	v.Logging = createLogging(in.LoggingConfig, t.name)

	applyOn := none
	if in.SnapStart != nil && in.SnapStart.ApplyOn != nil {
		applyOn = *in.SnapStart.ApplyOn
	}

	v.SnapStart = lambdaapi.SnapStartResponse{ApplyOn: new(applyOn), OptimizationStatus: new("Off")}
	v.RuntimeARN = runtimeVersionARN(t.region)

	return nil
}

// runtimeVersionARN is the RuntimeVersionArn LocalStack reports in region.
func runtimeVersionARN(region string) string {
	return "arn:" + account.Partition(region) + ":lambda:" + region + "::runtime:" + runtimeVersion
}

// createLogging is the LoggingConfig of a new function: Text to the
// function's own group, or JSON at INFO, with what the request names over it.
func createLogging(given *lambdaapi.LoggingConfig, name string) lambdaapi.LoggingConfig {
	base := lambdaapi.LoggingConfig{LogFormat: new(logText), LogGroup: new("/aws/lambda/" + name)}

	if given == nil {
		return base
	}

	if str(given.LogFormat) == logJSON {
		base = lambdaapi.LoggingConfig{
			ApplicationLogLevel: new(logLevelInfo), SystemLogLevel: new(logLevelInfo),
			LogGroup: new("/aws/lambda/" + name),
		}
	}

	return mergeLogging(base, *given)
}

// mergeLogging is base with every field given sets in its place.
func mergeLogging(base, given lambdaapi.LoggingConfig) lambdaapi.LoggingConfig {
	if given.LogFormat != nil {
		base.LogFormat = given.LogFormat
	}

	if given.ApplicationLogLevel != nil {
		base.ApplicationLogLevel = given.ApplicationLogLevel
	}

	if given.SystemLogLevel != nil {
		base.SystemLogLevel = given.SystemLogLevel
	}

	if given.LogGroup != nil {
		base.LogGroup = given.LogGroup
	}

	return base
}

// fetchCode stores the package a request names: the zip it carries, or the S3
// object. missing is the answer when it names neither.
func (p *Provider) fetchCode(
	ctx context.Context, c *call, zipFile []byte, bucket, key, objectVersion *string, missing string,
) (*codeRef, error) {
	switch {
	case len(zipFile) > 0:
		return p.storeZip(zipFile)
	case str(bucket) != "":
		return p.storeS3(ctx, c, *bucket, str(key), objectVersion)
	default:
		return nil, serviceError(missing)
	}
}

// has reports whether the State holds a function of that name.
func (s *State) has(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return s.functions[name] != nil
}

// insertFunction adds the function t with $LATEST v, its tags, and version 1
// with Publish, and answers CreateFunction.
func (p *Provider) insertFunction(
	s *State, t target, v *version, in *lambdaapi.CreateFunctionInput,
) (*lambdaapi.FunctionConfiguration, error) {
	p.transfer.RLock()
	defer p.transfer.RUnlock()

	// The layers are found again under the transfer lock, which keeps their
	// packages from being removed until the function names them.
	if len(in.Layers) > 0 {
		refs, err := p.findLayers(in.Layers, t.account, t.region)
		if err != nil {
			if v.Code != nil {
				_ = p.blobs.Remove(v.Code.Blob)
			}

			return nil, err
		}

		v.Layers = refs
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.functions[t.name] != nil {
		if v.Code != nil {
			_ = p.blobs.Remove(v.Code.Blob)
		}

		return nil, exists(t.name)
	}

	v.LastModified = p.date()
	v.RevisionID = newRevision()
	v.Internal = randomID()
	v.Status = status{State: statePending, StateReasonCode: reasonCreating, StateReason: creatingMessage}

	fn := &function{
		Name: t.name, Seq: s.next(), Versions: map[string]*version{latest: v}, Aliases: map[string]*alias{},
		NextVersion: 1, Tags: map[string]string{},
	}
	maps.Copy(fn.Tags, in.Tags)
	s.functions[t.name] = fn
	p.start(s, fn, v)

	shown := v

	if in.Publish != nil && *in.Publish {
		shown = p.publishWithChanges(s, fn, nil)
	}

	return shown.out(t.name, t.account, t.region, outOptions{noUpdateStatus: true}), nil
}

// publishWithChanges publishes $LATEST as the next version, Pending until its
// own transition: a publish that CreateFunction or UpdateFunctionCode asks
// for. It returns the version published, or the last one when $LATEST has
// not changed since. The caller holds s's lock for writing.
func (p *Provider) publishWithChanges(s *State, fn *function, description *string) *version {
	v, created := p.newVersion(fn, description)
	if created {
		p.start(s, fn, v)
	}

	return v
}

// newVersion adds the next version of fn, a copy of $LATEST, Pending. When
// $LATEST has not changed since the last version, it adds none and returns
// that one. The caller holds the State's lock for writing.
func (*Provider) newVersion(fn *function, description *string) (*version, bool) {
	l := fn.latest()

	if prev := fn.Versions[strconv.Itoa(fn.NextVersion-1)]; fn.NextVersion > 1 && prev != nil &&
		prev.Internal == l.Internal {
		return prev, false
	}

	v := l.clone()
	v.Qualifier = strconv.Itoa(fn.NextVersion)
	fn.NextVersion++

	if description != nil {
		v.Description = *description
	}

	optimization := "Off"
	if str(l.SnapStart.ApplyOn) == "PublishedVersions" {
		optimization = "On"
	}

	v.SnapStart = lambdaapi.SnapStartResponse{ApplyOn: l.SnapStart.ApplyOn, OptimizationStatus: new(optimization)}
	v.Status = status{State: statePending, StateReasonCode: reasonCreating, StateReason: creatingMessage}
	v.RevisionID = newRevision()
	fn.Versions[v.Qualifier] = v

	return v, true
}

// GetFunction answers a function's configuration, its code's location and its
// tags. A qualifier names a version or an alias.
func (p *Provider) GetFunction(
	ctx context.Context, in *lambdaapi.GetFunctionInput,
) (*lambdaapi.GetFunctionOutput, error) {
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

	fn := s.functions[t.name]
	if fn == nil {
		return nil, notFoundARN(arnOf(t.name, t.qualifier, t.account, t.region))
	}

	v, o, err := fn.qualified(t)
	if err != nil {
		return nil, err
	}

	out := &lambdaapi.GetFunctionOutput{Configuration: v.out(t.name, t.account, t.region, o)}

	out.Code = p.codeLocation(v)

	if len(fn.Tags) > 0 {
		out.Tags = maps.Clone(fn.Tags)
	}

	if fn.Reserved != nil && *fn.Reserved != 0 {
		out.Concurrency = &lambdaapi.PutFunctionConcurrencyOutput{ReservedConcurrentExecutions: new(*fn.Reserved)}
	}

	return out, nil
}

// codeLocation is where GetFunction says v's package is: the URL a zip
// downloads from, or the image URI.
func (p *Provider) codeLocation(v *version) *lambdaapi.FunctionCodeLocation {
	switch {
	case v.Code != nil:
		return &lambdaapi.FunctionCodeLocation{Location: new(p.location(v.Code)), RepositoryType: new("S3")}
	case v.Image != nil:
		return &lambdaapi.FunctionCodeLocation{
			ImageUri: new(v.Image.URI), RepositoryType: new("ECR"), ResolvedImageUri: new(v.Image.resolvedImageURI()),
		}
	default:
		return nil
	}
}

// orLatest is a qualifier, or $LATEST when it is empty.
func orLatest(s string) string {
	if s == "" {
		return latest
	}

	return s
}

// GetFunctionConfiguration answers a version's configuration. A qualifier
// names a version or an alias, as AWS documents; LocalStack looks it up as a
// version only and answers an alias 404 (docs/compat.md).
func (p *Provider) GetFunctionConfiguration(
	ctx context.Context, in *lambdaapi.GetFunctionConfigurationInput,
) (*lambdaapi.FunctionConfiguration, error) {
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

	fn := s.functions[t.name]
	if fn == nil {
		return nil, notFoundARN(arnOf(t.name, t.qualifier, t.account, t.region))
	}

	v, o, err := fn.qualified(t)
	if err != nil {
		return nil, err
	}

	return v.out(t.name, t.account, t.region, o), nil
}

// qualified is the version t's qualifier names, $LATEST when it names none
// and the version an alias points at when it names an alias, with the
// options that print its ARN as the qualifier was given: unqualified without
// one, ending in the alias for an alias.
func (fn *function) qualified(t target) (*version, outOptions, error) {
	qualifier, o := t.qualifier, outOptions{arn: arnUnqualified}

	if qualifier != "" {
		o.arn = arnQualified
	}

	if qualifier != "" && isAlias(qualifier) {
		a := fn.Aliases[qualifier]
		if a == nil {
			return nil, o, notFoundARN(qualifiedARN(t.name, qualifier, t.account, t.region))
		}

		o.alias, qualifier = qualifier, a.FunctionVersion
	}

	v := fn.Versions[orLatest(qualifier)]
	if v == nil {
		return nil, o, notFoundARN(arnOf(t.name, qualifier, t.account, t.region))
	}

	return v, o, nil
}

// masterRegionPattern is the model's MasterRegion pattern.
const masterRegionPattern = `ALL|[a-z]{2}(-gov)?-[a-z]+-\d{1}`

// masterRegion matches a MasterRegion whole.
var masterRegion = regexp.MustCompile(`^(?:` + masterRegionPattern + `)$`)

// ListFunctions answers the functions of the call's account and region: their
// $LATEST, or with FunctionVersion ALL every version.
func (p *Provider) ListFunctions(
	ctx context.Context, in *lambdaapi.ListFunctionsInput,
) (*lambdaapi.ListFunctionsOutput, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	var failed []string

	if in.FunctionVersion != nil && *in.FunctionVersion != "ALL" {
		failed = append(failed, "Value '"+*in.FunctionVersion+"' at 'functionVersion' failed to satisfy "+
			"constraint: Member must satisfy enum value set: [ALL]")
	}

	if in.MasterRegion != nil && !masterRegion.MatchString(*in.MasterRegion) {
		failed = append(failed, "Value '"+*in.MasterRegion+"' at 'masterRegion' failed to satisfy constraint: "+
			"Member must satisfy regular expression pattern: "+masterRegionPattern)
	}

	if f := maxItemsFailure(in.MaxItems); f != "" {
		failed = append(failed, f)
	}

	if len(failed) > 0 {
		return nil, validation(validationMessage(failed))
	}

	// MasterRegion lists the Lambda@Edge replicas of functions whose master
	// is in that region, and gostack replicates none.
	if in.MasterRegion != nil {
		return &lambdaapi.ListFunctionsOutput{Functions: []lambdaapi.FunctionConfiguration{}}, nil
	}

	all := in.FunctionVersion != nil

	s := p.stateAt(c.account, c.region)
	s.mu.RLock()

	items := []lambdaapi.FunctionConfiguration{}

	for _, fn := range s.ordered() {
		if !all {
			items = append(items, *fn.latest().out(fn.Name, c.account, c.region, outOptions{list: true}))

			continue
		}

		for _, v := range fn.orderedVersions() {
			items = append(items, *v.out(fn.Name, c.account, c.region, outOptions{list: true, arn: arnQualified}))
		}
	}

	s.mu.RUnlock()

	shown, next := page(items, func(f lambdaapi.FunctionConfiguration) string { return *f.FunctionArn },
		in.Marker, atMost50(in.MaxItems))

	return &lambdaapi.ListFunctionsOutput{Functions: shown, NextMarker: next}, nil
}

// DeleteFunction deletes a function with its versions, aliases, tags and code,
// or, with a qualifier, one published version. The packages of the layers
// the deleted versions named are removed once nothing names them.
func (p *Provider) DeleteFunction(
	ctx context.Context, in *lambdaapi.DeleteFunctionInput,
) (*lambdaapi.DeleteFunctionOutput, error) {
	dropped, err := p.removeFunction(ctx, in)
	if err != nil {
		return nil, err
	}

	p.dropLayerCode(dropped)

	return &lambdaapi.DeleteFunctionOutput{StatusCode: new(int32(http.StatusNoContent))}, nil
}

// removeFunction is DeleteFunction, which answers the packages of the layers
// the deleted versions named.
func (p *Provider) removeFunction(ctx context.Context, in *lambdaapi.DeleteFunctionInput) ([]string, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), in.Qualifier)
	if err != nil {
		return nil, err
	}

	if t.qualifier != "" && isAlias(t.qualifier) {
		return nil, invalidParameter("Deletion of aliases is not currently supported.")
	}

	if t.qualifier == latest {
		return nil, invalidParameter("$LATEST version cannot be deleted without deleting the function.")
	}

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn := s.functions[t.name]
	if fn == nil {
		return nil, notFoundARN(functionARN(t.name, t.account, t.region))
	}

	if t.qualifier == "" {
		s.dropFunction(fn)
		p.urls.removeFunction(t.account, t.region, fn)
		p.dropCode(fn)
		p.retire(ctx, functionKey(t.account, t.region, t.name))

		return layerBlobs(slices.Collect(maps.Values(fn.Versions))...), nil
	}

	v := fn.Versions[t.qualifier]
	if v == nil {
		return nil, nil
	}

	delete(fn.Versions, t.qualifier)
	s.realloc(fn, func() { delete(fn.Provisioned, t.qualifier) })
	p.removeUnused(fn, v.Code)
	p.retire(ctx, functionKey(t.account, t.region, t.name)+t.qualifier+"/")

	return layerBlobs(v), nil
}
