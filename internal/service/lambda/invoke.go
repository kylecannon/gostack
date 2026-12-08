package lambda

import (
	"context"
	"encoding/base64"
	"errors"
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/request"
)

// The invocation types.
const (
	invokeEvent  = "Event"
	invokeSync   = "RequestResponse"
	invokeDryRun = "DryRun"
)

const (
	// logTail is how many bytes of the log LogType Tail returns.
	logTail = 4096
	// The random bytes of an X-Ray trace id and of its parent segment id.
	traceIDBytes     = 12
	traceParentBytes = 8
	// hexBase writes the epoch seconds of a trace id.
	hexBase = 16
)

// Invoke runs a function and answers its result: synchronously for
// RequestResponse, in the background for Event, and not at all for DryRun.
// The function runs in a container of AWS's runtime image, started through
// Docker with LocalStack's lambda-runtime-init, and its output goes to the
// log group /aws/lambda/<name>.
func (p *Provider) Invoke(ctx context.Context, in *lambdaapi.InvokeInput) (*lambdaapi.InvokeOutput, error) {
	run, t, err := p.prepare(ctx, in)
	if err != nil {
		return nil, err
	}

	if run == nil {
		return &lambdaapi.InvokeOutput{StatusCode: new(int32(http.StatusNoContent))}, nil
	}

	if str(in.InvocationType) == invokeEvent {
		// The invocation outlives the call, so it keeps none of its
		// cancellation; Close waits for it and every retry still armed. Every
		// try runs the version this call was routed to.
		ev := &asyncEvent{
			t: t, fn: run.spec.fn, version: run.spec.qualifier, invokedARN: run.invokedARN,
			payload: run.payload, requestID: run.requestID, invokedAt: p.now(), trace: run.trace.queued(),
		}
		ev.held = p.leaseQueued(ev)

		if !p.enqueue(ev) { //nolint:contextcheck // the invocation outlives the call
			return nil, invokeFailure(errShutdown, t, run.requestID)
		}

		return &lambdaapi.InvokeOutput{StatusCode: new(int32(http.StatusAccepted))}, nil
	}

	r, err := p.run(ctx, run)
	if err != nil {
		return nil, invokeFailure(err, t, run.requestID)
	}

	out := &lambdaapi.InvokeOutput{
		StatusCode: new(int32(http.StatusOK)), Payload: r.payload, ExecutedVersion: new(run.spec.qualifier),
	}

	if r.failed {
		out.FunctionError = new("Unhandled")
	}

	if str(in.LogType) == "Tail" {
		logs := []byte(r.logs)
		if len(logs) > logTail {
			logs = logs[len(logs)-logTail:]
		}

		out.LogResult = new(base64.StdEncoding.EncodeToString(logs))
	}

	return out, nil
}

// prepare checks an Invoke and reads what it runs. A DryRun ends here, with
// neither a run nor an error.
func (p *Provider) prepare(ctx context.Context, in *lambdaapi.InvokeInput) (*invocationRun, target, error) {
	c, err := callOf(ctx)
	if err != nil {
		return nil, target{}, err
	}

	t, err := c.resolve(str(in.FunctionName), in.Qualifier)
	if err != nil {
		return nil, t, err
	}

	spec, invokedARN, err := p.specOf(t)
	if err != nil {
		return nil, t, err
	}

	payload := in.Payload
	if payload == nil {
		payload = []byte("{}")
	}

	if !utf8.Valid(payload) {
		return nil, t, (&lambdaapi.InvalidRequestContentException{Type: user()}).Err(
			"Could not parse request body into json: Could not parse payload into json: " +
				"'utf-8' codec can't decode the payload")
	}

	switch invocationType := str(in.InvocationType); invocationType {
	case invokeDryRun:
		return nil, t, nil
	case "", invokeSync, invokeEvent:
	default:
		return nil, t, validation("1 validation error detected: Value '" + invocationType +
			"' at 'invocationType' failed to satisfy constraint: Member must satisfy enum value set: " +
			"[RequestResponse, Event, DryRun]")
	}

	id := requestID(ctx)

	eng, h, err := p.engineAndHost(ctx)
	if err != nil {
		return nil, t, conflict("The operation cannot be performed at this time. " +
			"The function is currently in the following state: Failed")
	}

	return &invocationRun{
		spec: spec, eng: eng, host: h, payload: payload, invokedARN: invokedARN, requestID: id,
		trace: parseTrace(incomingTrace(ctx)),
	}, t, nil
}

// requestID is the request id of the call in ctx, which an invocation keeps.
func requestID(ctx context.Context) string {
	rc, ok := request.From(ctx)
	if !ok || rc.RequestID == "" {
		return randomUUID()
	}

	return rc.RequestID
}

// randomUUID is a random version 4 UUID.
func randomUUID() string {
	h := randomHex(idBytes)

	return h[:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:]
}

// invokeFailure is the error Invoke answers for a run that could not end in
// a result, as LocalStack's provider words it.
func invokeFailure(err error, t target, id string) error {
	if _, ok := errors.AsType[*awserr.Error](err); ok {
		return err
	}

	if errors.Is(err, errStartupTimeout) {
		return serviceError("[" + id + "] Timeout while starting up lambda environment for function " +
			t.name + ":" + orLatest(t.qualifier))
	}

	return serviceError("[" + id + "] Internal error while executing lambda " + t.name + ":" +
		orLatest(t.qualifier) + ". Caused by " + err.Error())
}

// invocationRun is one invocation: what it runs, where, and with what.
type invocationRun struct {
	spec       *runSpec
	eng        Engine
	host       host
	payload    []byte
	invokedARN string
	requestID  string
	// trace is the caller's X-Amzn-Trace-Id, which the invocation's trace
	// header keeps.
	trace trace
	// held, when set, is the lease the invocation runs on, taken when it was
	// queued; run hands it back.
	held *heldLease
}

// run takes a lease and an environment, runs the invocation in it, writes
// its logs and hands both back. An environment that failed to start answers
// its error payload as a failed result, as LocalStack's version manager does.
// With no concurrency free it answers 429 and runs nothing.
func (p *Provider) run(ctx context.Context, r *invocationRun) (result, error) {
	var (
		spec *runSpec
		done func()
	)

	if r.held != nil {
		spec, done = r.held.spec, r.held.done
	} else {
		var err error

		spec, done, err = p.lease(r.spec)
		if err != nil {
			return result{}, err
		}
	}

	defer done()

	e, err := p.acquire(ctx, r.eng, spec, r.host)
	if err != nil {
		if se, ok := errors.AsType[*startError](err); ok {
			return result{payload: se.payload, failed: true}, nil
		}

		return result{}, err
	}

	res, err := p.send(ctx, e, invokeRequest{
		InvokeID: r.requestID, FunctionARN: r.invokedARN, Payload: string(r.payload),
		TraceID: r.trace.header(),
	}, time.Duration(spec.timeout)*time.Second)
	if err != nil {
		p.discard(ctx, r.eng, e)

		return res, err
	}

	p.writeLogs(ctx, e, res.logs)

	p.release(ctx, r.eng, e, p.settings().KeepAlive)

	return res, nil
}

// headerTrace is the request header of the caller's X-Ray trace.
const headerTrace = "X-Amzn-Trace-Id"

// untracedKey marks a context whose call's X-Amzn-Trace-Id an invocation
// does not keep: InvokeAsync's, whose model says it does not propagate one.
type untracedKey struct{}

// incomingTrace is the X-Amzn-Trace-Id of the call in ctx, empty when it has
// none or does not pass it on.
func incomingTrace(ctx context.Context) string {
	rc, ok := request.From(ctx)
	if !ok || rc.Request == nil || ctx.Value(untracedKey{}) != nil {
		return ""
	}

	return rc.Request.Header.Get(headerTrace)
}

// traceHeader is the X-Ray trace header an invocation runs with, as
// LocalStack's execution_environment.py makes it from the caller's
// (trace_header.py): its Root and Parent, a new one of each where it has
// none, always Sampled=1, which lambda-runtime-init needs, then its Lineage
// and its other fields but Self, a later field of a key over an earlier one
// in its place. A Root or Parent given empty stays empty and is left out, as
// trace_header.py writes only one that is set; a Lineage given empty is
// written. A field without = but Self makes the whole header malformed, read
// as none.
func traceHeader(incoming string) string {
	return parseTrace(incoming).header()
}

// header is the trace header an invocation of t runs with, as traceHeader
// says.
func (t trace) header() string {
	var root, parent string
	if t.root == nil {
		root = newTraceRoot()
	} else {
		root = *t.root
	}

	if t.parent == nil {
		parent = randomHex(traceParentBytes)
	} else {
		parent = *t.parent
	}

	var parts []string
	if root != "" {
		parts = append(parts, "Root="+root)
	}

	if parent != "" {
		parts = append(parts, "Parent="+parent)
	}

	parts = append(parts, "Sampled=1")
	if t.lineage != nil {
		parts = append(parts, "Lineage="+*t.lineage)
	}

	for _, key := range t.keys {
		parts = append(parts, key+"="+t.data[key])
	}

	return strings.Join(parts, ";")
}

// newTraceRoot is a new X-Ray trace id, as TraceId().to_id makes it.
func newTraceRoot() string {
	return "1-" + strconv.FormatInt(time.Now().Unix(), hexBase) + "-" + randomHex(traceIDBytes)
}

// trace is a caller's trace header as trace_header.py reads it: nil is a
// field not given.
type trace struct {
	root, parent, lineage *string
	// keys are the other fields' keys in the order first given, and data
	// their last values.
	keys []string
	data map[string]string
}

// queued is t as an Event invocation runs with it on every try: LocalStack's
// TraceContextParser gives a call with no Root a new one before the
// invocation is queued; it writes the header out when it queues it, leaving
// out an empty Root or Parent, and reads it back when it runs, so an empty
// Parent is then not given and one is made for each try. An empty Root stays
// left out, as the header the invocation is queued with never gets one.
func (t trace) queued() trace {
	if t.root == nil {
		root := newTraceRoot()
		t.root = &root
	}

	if t.parent != nil && *t.parent == "" {
		t.parent = nil
	}

	return t
}

// parseTrace reads a caller's trace header, the zero trace when it has none
// or is malformed.
func parseTrace(incoming string) trace {
	var t trace

	incoming = strings.TrimSpace(incoming)
	if incoming == "" {
		return t
	}

	for part := range strings.SplitSeq(incoming, ";") {
		key, value, ok := strings.Cut(part, "=")
		if key == "Self" {
			continue
		}

		if !ok {
			return trace{}
		}

		// trace_header.py keeps what follows the key up to a second =.
		value, _, _ = strings.Cut(value, "=")

		switch key {
		case "Root":
			t.root = &value
		case "Parent":
			t.parent = &value
		case "Lineage":
			t.lineage = &value
		case "Sampled":
		default:
			if t.data == nil {
				t.data = map[string]string{}
			}

			if _, seen := t.data[key]; !seen {
				t.keys = append(t.keys, key)
			}

			t.data[key] = value
		}
	}

	return t
}

// specOf reads what an invocation of t runs: the version its qualifier names,
// or that an alias routes to, and the ARN the function sees it invoked by.
func (p *Provider) specOf(t target) (*runSpec, string, error) {
	invoked := arnOf(t.name, t.qualifier, t.account, t.region)

	s := p.stateAt(t.account, t.region)

	s.mu.RLock()
	defer s.mu.RUnlock()

	fn := s.functions[t.name]
	if fn == nil {
		if t.qualifier == "" {
			invoked = qualifiedARN(t.name, latest, t.account, t.region)
		}

		return nil, "", notFoundARN(invoked)
	}

	qualifier := orLatest(t.qualifier)

	if isAlias(qualifier) {
		a := fn.Aliases[qualifier]
		if a == nil {
			return nil, "", notFoundARN(invoked)
		}

		qualifier = a.FunctionVersion

		for version, weight := range a.Weights {
			if rand.Float64() < weight { //nolint:gosec // routing, not a secret
				qualifier = version
			}

			break
		}
	}

	v := fn.Versions[qualifier]
	if v == nil {
		return nil, "", notFoundARN(invoked)
	}

	if v.Status.State == statePending {
		return nil, "", conflict("The operation cannot be performed at this time. " +
			"The function is currently in the following state: Pending")
	}

	return specFrom(t, fn, v), invoked, nil
}

// specFrom is what an invocation of the version v of fn runs. The caller
// holds the State's lock.
func specFrom(t target, fn *function, v *version) *runSpec {
	spec := &runSpec{
		fn: fn, account: t.account, region: t.region, name: t.name, qualifier: v.Qualifier, revision: v.RevisionID,
		runtime: v.Runtime, handler: v.Handler, role: v.Role, timeout: v.Timeout, memory: v.MemorySize,
		env: maps.Clone(v.Environment), code: v.Code, logFormat: str(v.Logging.LogFormat),
		appLogLevel: str(v.Logging.ApplicationLogLevel),
	}

	if len(v.Architectures) > 0 {
		spec.arch = v.Architectures[0]
	}

	if v.Image != nil {
		spec.image = v.Image.URI

		if ic := v.ImageConfig; ic != nil {
			spec.imageConfig = lambdaapi.ImageConfig{
				EntryPoint: slices.Clone(ic.EntryPoint), Command: slices.Clone(ic.Command),
				WorkingDirectory: ic.WorkingDirectory,
			}
		}
	}

	for _, ref := range v.Layers {
		spec.layers = append(spec.layers, ref.Code)
	}

	return spec
}

// environmentOf is the environment of e's container, as LocalStack's
// execution_environment.py sets it: AWS's reserved variables, the
// lambda-runtime-init settings, then the function's own, and over every one
// of them the -e variables of LAMBDA_DOCKER_FLAGS, flagEnv.
func (p *Provider) environmentOf(
	ctx context.Context, spec *runSpec, h host, e *environment, set Settings, flagEnv map[string]string,
) []string {
	creds := p.credentials(ctx, spec)
	endpoint := "http://" + h.address

	env := map[string]string{
		"AWS_DEFAULT_REGION":              spec.region,
		"AWS_REGION":                      spec.region,
		"AWS_LAMBDA_FUNCTION_NAME":        spec.name,
		"AWS_LAMBDA_FUNCTION_MEMORY_SIZE": strconv.Itoa(int(spec.memory)),
		"AWS_LAMBDA_FUNCTION_VERSION":     spec.qualifier,
		"AWS_LAMBDA_INITIALIZATION_TYPE":  spec.initType(),
		"AWS_LAMBDA_LOG_GROUP_NAME":       e.group,
		"AWS_LAMBDA_LOG_STREAM_NAME":      e.stream,
		"AWS_ACCESS_KEY_ID":               creds.AccessKeyID,
		"AWS_SECRET_ACCESS_KEY":           creds.SecretAccessKey,
		"AWS_SESSION_TOKEN":               creds.SessionToken,
		"LAMBDA_TASK_ROOT":                taskRoot,
		"LAMBDA_RUNTIME_DIR":              "/var/runtime",
		"AWS_XRAY_CONTEXT_MISSING":        "LOG_ERROR",
		"AWS_XRAY_DAEMON_ADDRESS":         "127.0.0.1:2000",
		"_AWS_XRAY_DAEMON_PORT":           "2000",
		"_AWS_XRAY_DAEMON_ADDRESS":        "127.0.0.1",
		"TZ":                              ":UTC",
		"AWS_LAMBDA_FUNCTION_TIMEOUT":     strconv.Itoa(int(spec.timeout)),
		"LOCALSTACK_HOSTNAME":             hostOnly(h.address),
		"EDGE_PORT":                       portOnly(h.address),
		"LOCALSTACK_RUNTIME_ID":           e.id,
		"LOCALSTACK_RUNTIME_ENDPOINT":     endpoint + callbackPrefix + e.id,
		"LOCALSTACK_FUNCTION_ACCOUNT_ID":  spec.account,
		"LOCALSTACK_CHMOD_PATHS":          `[{"path": "/tmp", "mode": "0700"}]`,
		"AWS_ENDPOINT_URL":                endpoint,
	}

	if spec.logFormat == logJSON {
		env["AWS_LAMBDA_LOG_FORMAT"] = spec.logFormat
		env["AWS_LAMBDA_LOG_LEVEL"] = capitalize(spec.appLogLevel)
	}

	if spec.handler != "" {
		env["_HANDLER"] = spec.handler
	}

	if spec.runtime != "" {
		env["AWS_EXECUTION_ENV"] = "AWS_Lambda_rapid"
	}

	initSettings(env, set)
	maps.Copy(env, spec.env)
	maps.Copy(env, flagEnv)

	out := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}

	return out
}

// initSettings adds the lambda-runtime-init settings LocalStack sets from its
// configuration: LAMBDA_INIT_USER as LOCALSTACK_USER and
// LAMBDA_LIMITS_MAX_FUNCTION_PAYLOAD_SIZE_BYTES as
// LOCALSTACK_MAX_PAYLOAD_SIZE, each only when set.
func initSettings(env map[string]string, set Settings) {
	if set.InitUser != nil {
		env["LOCALSTACK_USER"] = *set.InitUser
	}

	if set.MaxPayloadSize != 0 {
		env["LOCALSTACK_MAX_PAYLOAD_SIZE"] = strconv.FormatInt(set.MaxPayloadSize, 10)
	}
}

// capitalize is Python's str.capitalize for ASCII: the first letter upper
// case, the rest lower.
func capitalize(s string) string {
	b := []byte(s)
	for i, c := range b {
		switch {
		case i == 0 && c >= 'a' && c <= 'z':
			b[i] = c - 'a' + 'A'
		case i > 0 && c >= 'A' && c <= 'Z':
			b[i] = c - 'A' + 'a'
		default:
		}
	}

	return string(b)
}
