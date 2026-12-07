package lambda

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/blob"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/logsink"
	"github.com/kylecannon/gostack/internal/protocol"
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
	// requestLimit is requestBodyLimit, replaced in tests.
	requestLimit int64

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
		settings:     settings,
		changed:      changed,
		states:       store.NewBundle(newState, (*State).reset),
		blobs:        blob.NewEphemeral(blob.DefaultSpillDir),
		client:       inproc.New(),
		sink:         logsink.New(),
		now:          time.Now,
		delay:        transitionDelay,
		timers:       transitions{armed: map[*time.Timer]func(){}},
		pollers:      newPollers(),
		later:        transitions{armed: map[*time.Timer]func(){}},
		envs:         newEnvironments(),
		leases:       newLeases(),
		urls:         newURLIndex(),
		connect:      connectDocker,
		requestLimit: requestBodyLimit,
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
		RaisedBody:     p.requestLimit,
	}
}

// mutatingOperations are the operations that change state. Every other one,
// the reads and the 501s, leaves it as it was.
var mutatingOperations = map[string]bool{
	opCreateFunction:                     true,
	opUpdateFunctionCode:                 true,
	opUpdateFunctionConfiguration:        true,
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

// requestBodyLimit is LAMBDA_LIMITS_CREATE_FUNCTION_REQUEST_SIZE: the longest
// CreateFunction body LocalStack takes, room for a zip at zippedLimit as base64
// json.
const requestBodyLimit = 70_167_211

// serve runs a call through the generated dispatcher, naming its operation
// with the generated router first when the gateway has not. CreateFunction and
// UpdateFunctionCode carry an inline zip, so their bodies may pass
// GOSTACK_MAX_REQUEST_BODY up to zipLimit (protocol.RaiseBody): a body that
// states a longer length is answered before it is read, and one of unknown
// length once it is read past its cap, which is GOSTACK_MAX_REQUEST_BODY when
// the heap had no room to raise it.
func (p *Provider) serve(w http.ResponseWriter, rc *request.Context) {
	r := rc.Request
	if r == nil {
		lambdaapi.Serve(p, w, rc)

		return
	}

	if claimHost(r.Host) {
		p.serveURL(w, rc)

		return
	}

	if rc.Operation == "" {
		if op, ok := lambdaapi.Route(r); ok {
			rc.Operation = op
		}
	}

	if limit := p.zipLimit(rc.Operation); limit > 0 {
		refused := readZipCall(r, rc.Operation, limit)
		if refused != nil {
			awsjson.WriteError(w, r, rc.RequestID, refused, awsjson.ErrorOptions{ContentType: "application/json"})

			return
		}
	}

	if rc.Operation == opCreateFunction || rc.Operation == opUpdateFunctionConfiguration {
		keepBody(rc)
	}

	lambdaapi.Serve(p, w, rc)
}

// zipLimit is the cap on the body of a call to op when it is raised past
// GOSTACK_MAX_REQUEST_BODY, and zero when it is not. CreateFunction is held to
// requestLimit whatever GOSTACK_MAX_REQUEST_BODY says, as LocalStack holds it.
// LocalStack does not limit UpdateFunctionCode, so it takes requestLimit or
// GOSTACK_MAX_REQUEST_BODY, the larger: with no GOSTACK_MAX_REQUEST_BODY, or
// one past requestLimit, it is read as any other call is.
func (p *Provider) zipLimit(op string) int64 {
	switch op {
	case opCreateFunction:
		return p.requestLimit
	case opUpdateFunctionCode:
		if most := protocol.MaxBody(); most == 0 || most >= p.requestLimit {
			return 0
		}

		return p.requestLimit
	default:
		return 0
	}
}

// readZipCall raises the cap on the body of r, a call to op that carries an
// inline zip, to limit and reads it, putting it back for the generated
// decoder. It answers a body longer than limit as too large, and one that
// states its length and that the heap has no room for as too large when it
// never fits and as throttled when it fits once other requests are answered.
// One that states no length and does not fit is read under MaxBody, as any
// other call is: when it is longer, it is put back whole and the generated
// decoder answers BodyTooLarge for its length. A body that fails to read is
// put back with its error, which the generated decoder answers.
func readZipCall(r *http.Request, op string, limit int64) *awserr.Error {
	tooLong := tooLarge("Request must be smaller than " + strconv.FormatInt(limit, 10) +
		" bytes for the " + op + " operation")

	if r.ContentLength > limit {
		return tooLong
	}

	err := protocol.RaiseBody(r.Context(), limit)
	switch {
	case errors.Is(err, protocol.ErrNoHeapRoom):
		return tooLarge("Request body does not fit the memory gostack may use for the " + op + " operation")
	case err != nil:
		return protocol.ThrottledJSON()
	}

	body, err := protocol.ReadRequest(r)
	protocol.PutBack(r, body, err)

	if err == nil && int64(len(body)) > limit {
		return tooLong
	}

	return nil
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
