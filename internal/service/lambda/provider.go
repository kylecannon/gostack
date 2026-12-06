package lambda

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/blob"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/logsink"
	"github.com/kylecannon/gostack/internal/protocol/awsjson"
	"github.com/kylecannon/gostack/internal/request"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/store"
)

// serviceName is Lambda's name in the catalog and in PERSIST_*.
const serviceName = "lambda"

// transitionDelay is how long a created or updated version stays Pending or
// InProgress before it turns Active and Successful. LocalStack starts the
// version's runtime in that time; a client that reads the function right
// after an update sees InProgress, as it does against AWS.
const transitionDelay = 100 * time.Millisecond

// Settings is what Lambda reads of the configuration on each call.
type Settings struct {
	// Host is LOCALSTACK_HOST, host:port, which Code.Location URLs point at.
	Host string
	// GatewayPort is the port of the first GATEWAY_LISTEN address, which a
	// function reaches gostack on.
	GatewayPort int
	// InDocker is whether gostack runs in a container, whose network a
	// function's container then joins.
	InDocker bool
	// MainContainerName is MAIN_CONTAINER_NAME, the name a function's
	// container name starts with when gostack cannot find its own container.
	MainContainerName string
	// DockerNetwork is LAMBDA_DOCKER_NETWORK: the networks a function's
	// container joins, the first of them its main one.
	DockerNetwork string
	// HostnameFromLambda is HOSTNAME_FROM_LAMBDA, the host a function reaches
	// gostack by, in place of gostack's address on the main network.
	HostnameFromLambda string
	// KeepAlive is LAMBDA_KEEPALIVE_MS: how long a function's container waits
	// idle for its next invocation before it is removed. Zero removes it
	// right after each invocation; the configuration sets the default.
	KeepAlive time.Duration
	// StartupTimeout is LAMBDA_RUNTIME_ENVIRONMENT_TIMEOUT: how long a new
	// container has to report ready.
	StartupTimeout time.Duration
	// InitPath is LAMBDA_INIT_BIN_PATH: LocalStack's lambda-runtime-init,
	// which is copied into every function's container as its entrypoint.
	// Empty is DefaultInitPath.
	InitPath string
	// RetryBaseDelay is LAMBDA_RETRY_BASE_DELAY_SECONDS: the n-th retry of an
	// asynchronous invocation waits n times it.
	RetryBaseDelay time.Duration
	// DockerFlags is LAMBDA_DOCKER_FLAGS: docker run flags every function's
	// container is made with (dockerFlagsOf).
	DockerFlags string
	// IgnoreArchitecture is LAMBDA_IGNORE_ARCHITECTURE: a container runs on
	// the Docker host's platform, whatever its function's architecture.
	IgnoreArchitecture bool
	// InitUser is LAMBDA_INIT_USER: lambda-runtime-init's LOCALSTACK_USER,
	// unset when nil and empty when set empty, as LocalStack sets it.
	InitUser *string
	// MaxPayloadSize is LAMBDA_LIMITS_MAX_FUNCTION_PAYLOAD_SIZE_BYTES:
	// lambda-runtime-init's LOCALSTACK_MAX_PAYLOAD_SIZE, unset when zero.
	MaxPayloadSize int64
}

// Provider implements Lambda's control plane, functions, their code,
// versions, aliases and tags, and Invoke, which runs a function in a
// container. Every other operation answers 501, because it embeds
// lambdaapi.Unimplemented.
type Provider struct {
	lambdaapi.Unimplemented

	settings func() Settings
	changed  func(name string)
	states   *store.Bundle[State]
	// blobs holds the zip packages: an ephemeral store until UseBlobs gives
	// the persistence engine's assets.
	blobs blob.Store
	// client calls S3 for a package named by bucket and key.
	client *inproc.Client
	// sink writes functions' output to CloudWatch Logs.
	sink *logsink.Sink
	// now is the clock, replaced in tests.
	now func() time.Time
	// delay is transitionDelay, replaced in tests.
	delay time.Duration

	// transfer is held for writing by Restore and Reset, and for reading by
	// every call that changes state, so a call never writes into a State that
	// Restore is replacing.
	transfer sync.RWMutex
	// restored is the blob ids the last Restore read, for Restored.
	restored []string

	timers transitions
	// gen numbers the transitions armed (start).
	gen atomic.Uint64

	// pollers run the event source mappings' pollers, which start once bound
	// is set: bind sets it once the in-process client can reach the sources.
	pollers *pollers
	bound   atomic.Bool
	// later holds the timers of asynchronous invocations waiting to be
	// retried. It is apart from timers, which tests fire to settle versions.
	later transitions
	// beforeTry, when set, runs as each try of an asynchronous invocation
	// starts. Tests hold the tries with it; it is nil otherwise.
	beforeTry func()

	// envs are the containers functions run in.
	envs *environments
	// leases count the invocations running, against the concurrency free.
	leases *leases
	// urls finds a function URL by its id.
	urls *urlIndex
	// connect reaches the container engine, Docker unless a test replaces it.
	connect func(context.Context) (Engine, error)
	// engine and host are set by the first invocation that reaches the
	// engine, under engineMu.
	engineMu sync.Mutex
	engine   Engine
	host     host
}

var _ lambdaapi.Handler = (*Provider)(nil)

// New returns a Provider with no functions. changed reports a change made
// outside a call, a version turning Active, by the service's name.
func New(settings func() Settings, changed func(name string)) *Provider {
	return &Provider{
		settings: settings,
		changed:  changed,
		states:   store.NewBundle(newState, (*State).reset),
		blobs:    blob.NewEphemeral(blob.DefaultSpillDir),
		client:   inproc.New(),
		sink:     logsink.New(),
		now:      time.Now,
		delay:    transitionDelay,
		timers:   transitions{armed: map[*time.Timer]func(){}},
		pollers:  newPollers(),
		later:    transitions{armed: map[*time.Timer]func(){}},
		envs:     newEnvironments(),
		leases:   newLeases(),
		urls:     newURLIndex(),
		connect:  connectDocker,
	}
}

// UseBlobs makes Lambda keep the packages it stores from now on in blobs. It
// is called once, after state has loaded and before Lambda serves.
func (p *Provider) UseBlobs(blobs blob.Store) {
	p.blobs = blobs
}

// Registration describes Lambda to the gateway: the generated dispatcher in
// front of p, the route Code.Location URLs point at, and the lifecycle of its
// state.
func (p *Provider) Registration() service.Registration {
	return service.Registration{
		Metadata:       lambdaapi.Metadata,
		Serve:          p.serve,
		ClaimHost:      claimHost,
		Mount:          p.mount,
		DeveloperMount: p.mountDeveloper,
		Mutating:       mutating,
		Persist:        p,
		Reset:          p.Reset,
		Shutdown:       p.shutdown,
		Close:          p.Close,
		Bind:           p.bind,
		Handler:        p,
	}
}

// mutatingOperations are the operations that change state. Every other one,
// the reads and the 501s, leaves it as it was.
var mutatingOperations = map[string]bool{
	opCreateFunction:                     true,
	"UpdateFunctionCode":                 true,
	"UpdateFunctionConfiguration":        true,
	opDeleteFunction:                     true,
	"PublishVersion":                     true,
	"CreateAlias":                        true,
	"UpdateAlias":                        true,
	"DeleteAlias":                        true,
	"TagResource":                        true,
	"UntagResource":                      true,
	"CreateEventSourceMapping":           true,
	"UpdateEventSourceMapping":           true,
	"DeleteEventSourceMapping":           true,
	"PutFunctionEventInvokeConfig":       true,
	"UpdateFunctionEventInvokeConfig":    true,
	"DeleteFunctionEventInvokeConfig":    true,
	"PutFunctionConcurrency":             true,
	"DeleteFunctionConcurrency":          true,
	"AddPermission":                      true,
	"RemovePermission":                   true,
	"CreateFunctionUrlConfig":            true,
	"UpdateFunctionUrlConfig":            true,
	"DeleteFunctionUrlConfig":            true,
	"CreateCodeSigningConfig":            true,
	"UpdateCodeSigningConfig":            true,
	"DeleteCodeSigningConfig":            true,
	"PutFunctionCodeSigningConfig":       true,
	"DeleteFunctionCodeSigningConfig":    true,
	"PutFunctionRecursionConfig":         true,
	"PutRuntimeManagementConfig":         true,
	"PublishLayerVersion":                true,
	"DeleteLayerVersion":                 true,
	"AddLayerVersionPermission":          true,
	"RemoveLayerVersionPermission":       true,
	"PutProvisionedConcurrencyConfig":    true,
	"DeleteProvisionedConcurrencyConfig": true,
}

// mutating is the persistence rule of Lambda: only the operations it
// implements that change state mark it dirty.
func mutating(operation string) bool {
	return mutatingOperations[operation]
}

// Reset empties the functions of an account and region in place, removes
// their code and retires their containers. An empty account or region
// matches every one, as in store.Bundle.Reset.
func (p *Provider) Reset(accountID, region string) {
	p.transfer.Lock()
	defer p.transfer.Unlock()

	// dropped are the packages of the layers taken and of the layers the
	// functions taken name, which may be another State's.
	var dropped []string

	p.states.Range(func(a, r string, s *State) bool {
		if (accountID != "" && a != accountID) || (region != "" && r != region) {
			return true
		}

		gone := s.take()

		for _, m := range gone.mappings {
			p.disarm(m)
		}

		for name, fn := range gone.functions {
			p.urls.removeFunction(a, r, fn)
			p.dropCode(fn)
			p.retire(context.Background(), functionKey(a, r, name))

			dropped = append(dropped, layerBlobs(slices.Collect(maps.Values(fn.Versions))...)...)
		}

		dropped = slices.AppendSeq(dropped, blobsOf(nil, gone.layers))

		return true
	})

	// A layer's package stays while a State not reset names it.
	p.removeUnnamed(dropped)
}

// Close stops the pollers, the transitions and retries still armed, removes
// every function's container and lets go of the packages the store holds,
// when it is one that can be closed.
func (p *Provider) Close(ctx context.Context) {
	p.pollers.close(ctx)
	p.later.stop(ctx)
	p.timers.stop(ctx)

	eng := p.engineIfConnected()
	p.envs.close(ctx, eng)

	if closer, ok := eng.(interface{ Close() }); ok {
		closer.Close()
	}

	p.client.Close()

	if closer, ok := p.blobs.(interface{ Close() }); ok {
		closer.Close()
	}
}

// shutdown stops the pollers and ends every wait for a container, so neither
// holds the gateway's drain.
func (p *Provider) shutdown() {
	p.pollers.shutdown()
	p.envs.shutdown()
}

// bind gives Lambda's in-process clients the gateway's handler.
func (p *Provider) bind(h http.Handler) {
	p.client.Bind(h)
	p.sink.Bind(h)
	p.bound.Store(true)
	p.armAll()
}

// createRequestLimit is LAMBDA_LIMITS_CREATE_FUNCTION_REQUEST_SIZE: the
// longest CreateFunction body LocalStack takes.
const createRequestLimit = 70_167_211

// serve runs a call through the generated dispatcher. A CreateFunction whose
// stated length is over LocalStack's limit is answered before its body is read.
func (p *Provider) serve(w http.ResponseWriter, rc *request.Context) {
	if r := rc.Request; r != nil && claimHost(r.Host) {
		p.serveURL(w, rc)

		return
	}

	if r := rc.Request; r != nil && r.Method == http.MethodPost && r.ContentLength > createRequestLimit &&
		r.URL.Path == "/2015-03-31/functions" {
		err := tooLarge("Request must be smaller than 70167211 bytes for the CreateFunction operation")
		awsjson.WriteError(w, r, rc.RequestID, err, awsjson.ErrorOptions{ContentType: contentJSON})

		return
	}

	if r := rc.Request; r != nil && carriesEnvironment(r) {
		keepBody(rc)
	}

	lambdaapi.Serve(p, w, rc)
}

// carriesEnvironment reports whether r calls an operation that takes
// Environment: CreateFunction or UpdateFunctionConfiguration.
func carriesEnvironment(r *http.Request) bool {
	path := r.URL.Path

	return (r.Method == http.MethodPost && path == "/2015-03-31/functions") ||
		(r.Method == http.MethodPut && strings.HasPrefix(path, "/2015-03-31/functions/") &&
			strings.HasSuffix(path, "/configuration"))
}

// stateAt returns the State of an account and region. A place that is not
// valid UTF-8 gets an empty State nothing else reaches, so it never becomes a
// key a snapshot would write as U+FFFD.
func (p *Provider) stateAt(accountID, region string) *State {
	if !utf8.ValidString(accountID) || !utf8.ValidString(region) {
		return newState(accountID, region)
	}

	return p.states.Get(accountID, region)
}

// call is what an operation needs of the request: its place and name.
type call struct {
	account, region, operation string
}

// callOf returns the call the gateway put in ctx.
func callOf(ctx context.Context) (call, error) {
	rc, ok := request.From(ctx)
	if !ok {
		return call{}, awserr.Internal("the request context is missing")
	}

	return call{account: rc.AccountID, region: rc.Region, operation: rc.Operation}, nil
}

// date is the clock's time as LastModified.
func (p *Provider) date() string {
	return lambdaDate(p.now())
}
