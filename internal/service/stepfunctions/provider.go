package stepfunctions

import (
	"context"
	"encoding/base64"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/kylecannon/gostack/internal/account"
	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/request"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/store"
)

// Provider implements state machines, their versions and aliases, tags, and
// executions of JSONPath machines. Every other operation answers 501, because
// it embeds sfnapi.Unimplemented.
type Provider struct {
	sfnapi.Unimplemented

	states *store.Bundle[State]
	// settings are read on each call that needs them.
	settings func() Settings
	// mock is the SFN_MOCK_CONFIG file last read.
	mock *mockFile
	// logs is how a logging configuration's log group is checked, and how
	// Task states and Map states call other services.
	logs *inproc.Client
	// now is the clock, replaced in tests.
	now func() time.Time
	// newRevisionID makes the id of a revision, replaced in tests.
	newRevisionID func() string
	// timers wake the executions waiting on a Wait state or a retry.
	timers *timers
	// stopping is closed by Shutdown, releasing every StartSyncExecution
	// still waiting.
	stopping chan struct{}
	stopOnce sync.Once
}

var _ sfnapi.Handler = (*Provider)(nil)

// New returns a Provider with no state machines, reading its settings through
// settings; nil reads the defaults. Its logging checks and service calls fail
// with inproc.ErrNotBound until the gateway binds it.
func New(settings func() Settings) *Provider {
	if settings == nil {
		settings = func() Settings { return Settings{} }
	}

	return &Provider{
		states:        store.NewBundle(newState, (*State).reset),
		settings:      settings,
		mock:          &mockFile{},
		logs:          inproc.New(),
		now:           time.Now,
		newRevisionID: newUUID,
		timers:        &timers{},
		stopping:      make(chan struct{}),
	}
}

// Registration describes Step Functions to the gateway: the generated
// dispatcher in front of p, the lifecycle of its state and the handler it
// calls CloudWatch Logs through.
func (p *Provider) Registration() service.Registration {
	return service.Registration{
		Metadata: sfnapi.Metadata,
		Serve:    p.serve,
		Mutating: mutating,
		Persist:  p,
		Reset:    p.Reset,
		Shutdown: p.Shutdown,
		Close:    p.Close,
		Bind:     p.logs.Bind,
		Handler:  p,
	}
}

// mutatingOperations are the operations that change what a snapshot saves.
// Every other one leaves that as it was, the changes of an execution and of
// its map runs included.
var mutatingOperations = map[string]bool{
	"CreateStateMachine":         true,
	"UpdateStateMachine":         true,
	"DeleteStateMachine":         true,
	"PublishStateMachineVersion": true,
	"DeleteStateMachineVersion":  true,
	"CreateStateMachineAlias":    true,
	"UpdateStateMachineAlias":    true,
	"DeleteStateMachineAlias":    true,
	"TagResource":                true,
	"UntagResource":              true,
	"CreateActivity":             true,
	"DeleteActivity":             true,
}

// mutating is the persistence rule of Step Functions: only the operations it
// implements that change state mark it dirty.
func mutating(operation string) bool {
	return mutatingOperations[operation]
}

// Reset empties the state of an account and region in place. An empty account
// or region matches every one, as in store.Bundle.Reset.
func (p *Provider) Reset(accountID, region string) {
	p.states.Reset(accountID, region)
}

// serve runs a call through the generated dispatcher.
func (p *Provider) serve(w http.ResponseWriter, rc *request.Context) {
	sfnapi.Serve(p, w, rc)
}

// call is what an operation needs of the request: its place and its State.
type call struct {
	account string
	region  string
	state   *State
}

// callOf returns the call the gateway put in ctx. A place that is not valid
// UTF-8 gets an empty State nothing else reaches, so it never becomes a key a
// snapshot would write as U+FFFD.
func (p *Provider) callOf(ctx context.Context) (call, error) {
	rc, ok := request.From(ctx)
	if !ok {
		return call{}, awserr.Internal("the request context is missing")
	}

	c := call{account: rc.AccountID, region: rc.Region}
	if utf8.ValidString(c.account) && utf8.ValidString(c.region) {
		c.state = p.states.Get(c.account, c.region)
	} else {
		c.state = newState(c.account, c.region)
	}

	return c, nil
}

// machineARN is the ARN of the state machine name in the call's place.
func (c call) machineARN(name string) string {
	return "arn:" + account.Partition(c.region) + ":states:" + c.region + ":" + c.account + ":stateMachine:" + name
}

// partitions are the partitions an ARN may name, as LocalStack's
// ARN_PARTITION_REGEX lists them.
const partitions = `(aws|aws-cn|aws-eusc|aws-iso|aws-iso-b|aws-iso-e|aws-iso-f|aws-us-gov)`

var (
	// machineARNPattern is LocalStack's _STATE_MACHINE_ARN_REGEX: a state
	// machine, a version (":<n>") or an alias.
	machineARNPattern = regexp.MustCompile(`^arn:` + partitions +
		`:states:[a-z0-9-]+:[0-9]{12}:stateMachine:[a-zA-Z0-9-_.]+(:\d+)?(:[a-zA-Z0-9-_.]+)*(?:#[a-zA-Z0-9-_]+)?$`)
	// aliasARNPattern is LocalStack's _ALIAS_ARN_REGEX.
	aliasARNPattern = regexp.MustCompile(`^arn:` + partitions +
		`:states:[a-z0-9-]+:[0-9]{12}:stateMachine:[A-Za-z0-9_.-]+:[A-Za-z_.-]+[A-Za-z0-9_.-]{0,80}$`)
)

// invalidARN is the InvalidArn error for arn. AWS names a missing "arn:"
// prefix (test_describe_invalid_arn_sm); any other fault gets LocalStack's
// text, which does not say which part is wrong.
func invalidARN(arn string) error {
	if !strings.HasPrefix(arn, "arn:") {
		return sfnapi.NewInvalidArn("Invalid Arn: 'Invalid ARN prefix: " + arn + "'")
	}

	return sfnapi.NewInvalidArn("Invalid arn: '" + arn + "'")
}

// checkMachineARN refuses an ARN that is not a state machine's, a version's
// or an alias's.
func checkMachineARN(arn string) error {
	if !machineARNPattern.MatchString(arn) {
		return invalidARN(arn)
	}

	return nil
}

// checkAliasARN refuses an ARN that is not an alias's.
func checkAliasARN(arn string) error {
	if !aliasARNPattern.MatchString(arn) {
		return invalidARN(arn)
	}

	return nil
}

// machineMissing is the StateMachineDoesNotExist error for arn.
func machineMissing(arn string) error {
	return sfnapi.NewStateMachineDoesNotExist("State Machine Does Not Exist: '" + arn + "'")
}

// errResourceMissing is the error for an alias that does not exist.
var errResourceMissing = sfnapi.NewResourceNotFound("Request references a resource that does not exist.")

// Pagination bounds, as LocalStack's assert_pagination_parameters_valid
// checks them.
const (
	defaultPageSize = 100
	maxPageSize     = 1000
	maxTokenLength  = 1024
)

// checkPaging refuses a page size or token over its bound, both at once in
// AWS's "N validation errors detected" form.
func checkPaging(maxResults *int32, nextToken *string) error {
	var problems []string

	if maxResults != nil && *maxResults > maxPageSize {
		problems = append(problems, "Value '"+strconv.Itoa(int(*maxResults))+
			"' at 'maxResults' failed to satisfy constraint: "+
			"Member must have value less than or equal to "+strconv.Itoa(maxPageSize))
	}

	if nextToken != nil && len(*nextToken) > maxTokenLength {
		problems = append(problems, "Value '"+*nextToken+
			"' at 'nextToken' failed to satisfy constraint: "+
			"Member must have length less than or equal to "+strconv.Itoa(maxTokenLength))
	}

	return validationErrors(problems)
}

// validationErrors is the error that names every one of problems, in AWS's "N
// validation errors detected" form, and nil when there is none.
func validationErrors(problems []string) error {
	switch len(problems) {
	case 0:
		return nil
	case 1:
		return sfnapi.NewValidationException("1 validation error detected: " + problems[0])
	default:
		return sfnapi.NewValidationException(strconv.Itoa(len(problems)) + " validation errors detected: " +
			strings.Join(problems, "; "))
	}
}

// pageSize is the page size a request asks for, 100 when it names none or 0.
func pageSize(maxResults *int32) int {
	if maxResults == nil || *maxResults <= 0 {
		return defaultPageSize
	}

	return int(*maxResults)
}

// tokenOf is the page token that starts a page at the resource arn: its ARN in
// base64, as LocalStack's get_next_page_token_from_arn makes it.
func tokenOf(arn string) string {
	return base64.StdEncoding.EncodeToString([]byte(arn))
}

// page cuts one page of size from items, whose ARNs arnOf gives, as
// LocalStack's PaginatedList.get_page does: the page starts at the item whose
// token is nextToken, or at the first when none is, and the next token is the
// token of the item after the page.
func page[T any](items []T, arnOf func(T) string, nextToken *string, size int) ([]T, *string) {
	if len(items) <= size && nextToken == nil {
		return items, nil
	}

	start := 0

	if nextToken != nil {
		for i := range items {
			if tokenOf(arnOf(items[i])) == *nextToken {
				start = i

				break
			}
		}
	}

	end := min(start+size, len(items))
	if end < len(items) {
		next := tokenOf(arnOf(items[end]))

		return items[start:end], &next
	}

	return items[start:end], nil
}

// deref is the string p points to, or "".
func deref(p *string) string {
	if p == nil {
		return ""
	}

	return *p
}
