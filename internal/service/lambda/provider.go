package lambda

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/blob"
	"github.com/kylecannon/gostack/internal/inproc"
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
}

// Provider implements Lambda's control plane: functions, their code, versions,
// aliases and tags. Every other operation, Invoke among them, answers 501,
// because it embeds lambdaapi.Unimplemented.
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
		now:      time.Now,
		delay:    transitionDelay,
		timers:   transitions{armed: map[*time.Timer]struct{}{}},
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
		DeveloperMount: p.mountDeveloper,
		Mutating:       mutating,
		Persist:        p,
		Reset:          p.Reset,
		Close:          p.Close,
		Bind:           p.client.Bind,
		Handler:        p,
	}
}

// mutatingOperations are the operations that change state. Every other one,
// the reads and the 501s, leaves it as it was.
var mutatingOperations = map[string]bool{
	opCreateFunction:              true,
	"UpdateFunctionCode":          true,
	"UpdateFunctionConfiguration": true,
	opDeleteFunction:              true,
	"PublishVersion":              true,
	"CreateAlias":                 true,
	"UpdateAlias":                 true,
	"DeleteAlias":                 true,
	"TagResource":                 true,
	"UntagResource":               true,
}

// mutating is the persistence rule of Lambda: only the operations it
// implements that change state mark it dirty.
func mutating(operation string) bool {
	return mutatingOperations[operation]
}

// Reset empties the functions of an account and region in place and removes
// their code. An empty account or region matches every one, as in
// store.Bundle.Reset.
func (p *Provider) Reset(accountID, region string) {
	p.transfer.Lock()
	defer p.transfer.Unlock()

	p.states.Range(func(a, r string, s *State) bool {
		if (accountID != "" && a != accountID) || (region != "" && r != region) {
			return true
		}

		for _, fn := range s.take() {
			p.dropCode(fn)
		}

		return true
	})
}

// Close stops the transitions still armed and lets go of the packages the
// store holds, when it is one that can be closed.
func (p *Provider) Close(ctx context.Context) {
	p.timers.stop(ctx)
	p.client.Close()

	if closer, ok := p.blobs.(interface{ Close() }); ok {
		closer.Close()
	}
}

// createRequestLimit is LAMBDA_LIMITS_CREATE_FUNCTION_REQUEST_SIZE: the
// longest CreateFunction body LocalStack takes.
const createRequestLimit = 70_167_211

// serve runs a call through the generated dispatcher. A CreateFunction whose
// stated length is over LocalStack's limit is answered before its body is read.
func (p *Provider) serve(w http.ResponseWriter, rc *request.Context) {
	if r := rc.Request; r != nil && r.Method == http.MethodPost && r.ContentLength > createRequestLimit &&
		r.URL.Path == "/2015-03-31/functions" {
		err := tooLarge("Request must be smaller than 70167211 bytes for the CreateFunction operation")
		awsjson.WriteError(w, r, rc.RequestID, err, awsjson.ErrorOptions{ContentType: "application/json"})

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
