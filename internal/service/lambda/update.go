package lambda

import (
	"context"
	"maps"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
)

// updating is the update status a changed $LATEST takes until its transition.
func updating(s status) status {
	s.LastUpdate = updateProgress
	s.LastUpdateReasonCode = reasonCreating
	s.LastUpdateReason = creatingMessage

	return s
}

// latestOf finds the function t names for an update of its $LATEST and checks
// revisionID against $LATEST's. The caller holds s's lock.
func latestOf(s *State, t target, revisionID *string) (*function, error) {
	fn := s.functions[t.name]
	if fn == nil {
		return nil, notFoundARN(functionARN(t.name, t.account, t.region))
	}

	if str(revisionID) != "" && *revisionID != fn.latest().RevisionID {
		return nil, preconditionFailed()
	}

	return fn, nil
}

// peekLatest is latestOf under s's read lock, with $LATEST's package type: the
// checks an update makes before it fetches code.
func peekLatest(s *State, t target, revisionID *string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	fn, err := latestOf(s, t, revisionID)
	if err != nil {
		return "", err
	}

	return fn.latest().PackageType, nil
}

// UpdateFunctionCode replaces the code of $LATEST, and publishes it as the
// next version with Publish.
func (p *Provider) UpdateFunctionCode(
	ctx context.Context, in *lambdaapi.UpdateFunctionCodeInput,
) (*lambdaapi.FunctionConfiguration, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, err
	}

	t, err := c.resolve(str(in.FunctionName), nil)
	if err != nil {
		return nil, err
	}

	t.qualifier = ""
	s := p.stateAt(t.account, t.region)

	packageType, err := peekLatest(s, t, in.RevisionId)
	if err != nil {
		return nil, err
	}

	code, image, err := p.updatePackage(ctx, &c, in, packageType)
	if err != nil {
		return nil, err
	}

	err = checkArchitectures(in.Architectures)
	if err == nil {
		var out *lambdaapi.FunctionConfiguration

		out, err = p.applyCode(s, t, in, code, image)
		if err == nil {
			return out, nil
		}
	}

	if code != nil {
		_ = p.blobs.Remove(code.Blob)
	}

	return nil, err
}

// updatePackage stores the zip an UpdateFunctionCode names, or reads its
// image, once it is checked against the function's package type.
func (p *Provider) updatePackage(
	ctx context.Context, c *call, in *lambdaapi.UpdateFunctionCodeInput, packageType string,
) (*codeRef, *imageRef, error) {
	hasZip := len(in.ZipFile) > 0 || str(in.S3Bucket) != ""
	hasImage := str(in.ImageUri) != ""

	switch {
	case hasZip && packageType == packageImage:
		return nil, nil, invalidParameter("Please provide ImageUri when updating a function with packageType Image.")
	case hasImage && packageType == packageZip:
		return nil, nil, invalidParameter("Please don't provide ImageUri when updating a function with packageType Zip.")
	default:
	}

	err := checkPublishTo(in.PublishTo)
	if err != nil {
		return nil, nil, err
	}

	switch {
	case hasZip:
		code, err := p.fetchCode(ctx, c, in.ZipFile, in.S3Bucket, in.S3Key, in.S3ObjectVersion, "")

		return code, nil, err
	case hasImage:
		return nil, imageCode(*in.ImageUri), nil
	default:
		return nil, nil, serviceError("A ZIP file, S3 bucket, or image is required")
	}
}

// applyCode puts code or image in $LATEST and starts its transition.
func (p *Provider) applyCode(
	s *State, t target, in *lambdaapi.UpdateFunctionCodeInput, code *codeRef, image *imageRef,
) (*lambdaapi.FunctionConfiguration, error) {
	p.transfer.RLock()
	defer p.transfer.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	fn, err := latestOf(s, t, in.RevisionId)
	if err != nil {
		return nil, err
	}

	old := fn.latest()
	if old.starting {
		return nil, inProgress(t)
	}

	v := old.clone()

	if code != nil {
		v.Code = code
	} else {
		v.Image = image
	}

	if len(in.Architectures) > 0 {
		v.Architectures = in.Architectures
	}

	p.replaceLatest(s, fn, v)
	p.removeUnused(fn, old.Code)

	shown, form := v, arnUnqualified

	if in.Publish != nil && *in.Publish {
		shown, form = p.publishWithChanges(s, fn, nil), arnQualified
	}

	return shown.out(t.name, t.account, t.region, outOptions{arn: form}), nil
}

// replaceLatest makes v, a changed copy of $LATEST, the function's $LATEST,
// InProgress until its transition. The caller holds s's lock for writing.
func (p *Provider) replaceLatest(s *State, fn *function, v *version) {
	v.LastModified = p.date()
	v.Internal = randomID()
	v.RevisionID = newRevision()
	v.Status = updating(fn.latest().Status)
	fn.Versions[latest] = v
	p.start(s, fn, v)
}

// UpdateFunctionConfiguration changes the configuration of $LATEST. The
// packages of the layers it takes off are removed once nothing names them.
func (p *Provider) UpdateFunctionConfiguration(
	ctx context.Context, in *lambdaapi.UpdateFunctionConfigurationInput,
) (*lambdaapi.FunctionConfiguration, error) {
	out, dropped, err := p.updateConfiguration(ctx, in)
	p.dropLayerCode(dropped)

	return out, err
}

// updateConfiguration is UpdateFunctionConfiguration, which also answers the
// packages of the layers $LATEST named before, when the update set its
// layers.
func (p *Provider) updateConfiguration(
	ctx context.Context, in *lambdaapi.UpdateFunctionConfigurationInput,
) (*lambdaapi.FunctionConfiguration, []string, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, nil, err
	}

	t, err := c.resolve(str(in.FunctionName), nil)
	if err != nil {
		return nil, nil, err
	}

	t.qualifier = ""

	p.transfer.RLock()
	defer p.transfer.RUnlock()

	// The layers are found under the transfer lock, which keeps their
	// packages from being removed until the function names them, and before
	// the function's State lock, since a layer may be in the same State.
	var layers layerFound
	if len(in.Layers) > 0 {
		layers.refs, layers.err = p.findLayers(in.Layers, t.account, t.region)
	}

	s := p.stateAt(t.account, t.region)

	s.mu.Lock()
	defer s.mu.Unlock()

	fn, err := latestOf(s, t, in.RevisionId)
	if err != nil {
		return nil, nil, err
	}

	v := fn.latest().clone()

	err = v.takeUpdate(ctx, in, layers)
	if err != nil {
		return nil, nil, err
	}

	if fn.latest().starting {
		return nil, nil, inProgress(t)
	}

	var dropped []string
	if in.Layers != nil {
		dropped = layerBlobs(fn.latest())
	}

	p.replaceLatest(s, fn, v)

	return v.out(t.name, t.account, t.region, outOptions{}), dropped, nil
}

// layerFound is what findLayers found of an update's layers.
type layerFound struct {
	refs []layerRef
	err  error
}

// takeUpdate sets what an UpdateFunctionConfiguration request changes, in
// LocalStack's order of checks.
func (v *version) takeUpdate(
	ctx context.Context, in *lambdaapi.UpdateFunctionConfigurationInput, layers layerFound,
) error {
	if in.Role != nil {
		err := checkRole(in.Role)
		if err != nil {
			return err
		}

		v.Role = *in.Role
	}

	err := checkEphemeral(in.EphemeralStorage)
	if err != nil {
		return err
	}

	v.takeScalars(in)

	if in.Runtime != nil {
		err = checkRuntime(in.Runtime)
		if err != nil {
			return err
		}

		v.Runtime = *in.Runtime
	}

	err = v.takeSnapStart(in.SnapStart)
	if err != nil {
		return err
	}

	if in.Environment != nil {
		env := in.Environment.Variables
		if env == nil {
			env = map[string]string{}
		}

		err = checkEnvironment(ctx, env)
		if err != nil {
			return err
		}

		v.Environment = maps.Clone(env)
	}

	// An empty list takes every layer off.
	if in.Layers != nil {
		if layers.err != nil {
			return layers.err
		}

		v.Layers = layers.refs
	}

	return nil
}

// takeSnapStart sets an update's SnapStart, when it has one, for the
// runtime the version has after the update.
func (v *version) takeSnapStart(in *lambdaapi.SnapStart) error {
	if in == nil {
		return nil
	}

	err := checkSnapStart(in, v.Runtime)
	if err != nil {
		return err
	}

	applyOn := none
	if in.ApplyOn != nil {
		applyOn = *in.ApplyOn
	}

	v.SnapStart = lambdaapi.SnapStartResponse{ApplyOn: new(applyOn), OptimizationStatus: new("Off")}

	return nil
}

// takeScalars sets the fields an update changes without a check.
func (v *version) takeScalars(in *lambdaapi.UpdateFunctionConfigurationInput) {
	if in.EphemeralStorage != nil {
		v.Ephemeral = defaultEphemeral
		if in.EphemeralStorage.Size != nil {
			v.Ephemeral = *in.EphemeralStorage.Size
		}
	}

	if in.ImageConfig != nil {
		v.ImageConfig = &lambdaapi.ImageConfig{
			Command: in.ImageConfig.Command, EntryPoint: in.ImageConfig.EntryPoint,
			WorkingDirectory: in.ImageConfig.WorkingDirectory,
		}
	}

	if in.LoggingConfig != nil {
		v.Logging = updateLogging(v.Logging, *in.LoggingConfig)
	}

	if in.TracingConfig != nil && str(in.TracingConfig.Mode) != "" {
		v.TracingMode = *in.TracingConfig.Mode
	}

	if in.Description != nil {
		v.Description = *in.Description
	}

	if in.Timeout != nil {
		v.Timeout = *in.Timeout
	}

	if in.MemorySize != nil {
		v.MemorySize = *in.MemorySize
	}

	if in.DeadLetterConfig != nil {
		v.DeadLetterARN = str(in.DeadLetterConfig.TargetArn)
	}

	if in.Handler != nil {
		v.Handler = *in.Handler
	}
}

// updateLogging merges given into last as LocalStack does: JSON brings INFO
// levels the request may override, and a switch from JSON to Text drops the
// levels.
func updateLogging(last, given lambdaapi.LoggingConfig) lambdaapi.LoggingConfig {
	if str(given.LogFormat) == logJSON {
		given = mergeLogging(lambdaapi.LoggingConfig{
			ApplicationLogLevel: new(logLevelInfo), SystemLogLevel: new(logLevelInfo),
		}, given)
	}

	merged := mergeLogging(last, given)

	if str(merged.LogFormat) == logText && str(last.LogFormat) == logJSON {
		merged.ApplicationLogLevel, merged.SystemLogLevel = nil, nil
	}

	return merged
}
