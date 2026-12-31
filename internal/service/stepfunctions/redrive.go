package stepfunctions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/kylecannon/gostack/internal/protocol/constraint"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

const (
	// redrivePeriod is how long after its end an execution can be redriven.
	redrivePeriod = 14 * 24 * time.Hour
	// maxClientTokens is how many of the client tokens that redrove an
	// execution are remembered, and clientTokenPeriod for how long.
	maxClientTokens   = 10
	clientTokenPeriod = 15 * time.Minute

	maxClientTokenLength = 64
	clientTokenCharset   = "[!-~]+"
)

// The values of DescribeExecution's redriveStatus.
const (
	statusRedrivable    = "REDRIVABLE"
	statusNotRedrivable = "NOT_REDRIVABLE"
)

var clientTokenPattern = constraint.NewPattern("^(?:" + clientTokenCharset + ")$")

// redriveTokens are the last redrives of an execution that a client token asked
// for, oldest first.
type redriveTokens []tokenRedrive

type tokenRedrive struct {
	token string
	at    time.Time
}

// dateOf is when token redrove the execution, the zero time when it did not or
// did too long before now.
func (t *redriveTokens) dateOf(token string, now time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}

	i := slices.IndexFunc(*t, func(r tokenRedrive) bool { return r.token == token })
	if i < 0 || now.Sub((*t)[i].at) >= clientTokenPeriod {
		return time.Time{}
	}

	return (*t)[i].at
}

// with is t with a redrive that token asked for at the time given.
func (t *redriveTokens) with(token string, at time.Time) *redriveTokens {
	if t == nil {
		return &redriveTokens{{token: token, at: at}}
	}

	last := slices.DeleteFunc(*t, func(r tokenRedrive) bool { return r.token == token })
	if len(last) == maxClientTokens {
		last = slices.Delete(last, 0, 1)
	}

	return new(append(last, tokenRedrive{token: token, at: at}))
}

func checkClientToken(token *string) error {
	if token == nil {
		return nil
	}

	var r constraint.Report

	switch n := constraint.Length(*token); {
	case n < 1:
		r.Value(nil, "clientToken", *token, "Member must have length greater than or equal to 1")
	case n > maxClientTokenLength:
		r.Value(nil, "clientToken", *token,
			"Member must have length less than or equal to "+strconv.Itoa(maxClientTokenLength))
	default:
	}

	if !clientTokenPattern.MatchString(*token) {
		r.Value(nil, "clientToken", *token, "Member must satisfy regular expression pattern: "+clientTokenCharset)
	}

	if r.Failed() {
		return sfnapi.NewValidationException(r.Message())
	}

	return nil
}

// notRedrivable is why e, whose run has come to r, cannot be redriven, or ""
// when it can. The caller holds the lock.
func (s *State) notRedrivable(e *execution, r asl.Result, now time.Time) string {
	switch {
	// One of the same name made since is another machine.
	case e.machine == nil || s.machines[e.machineARN] != e.machine:
		return "State machine is in DELETING status"
	case r.Status == asl.StatusRunning || r.Status == asl.StatusSucceeded:
		return "Execution is " + r.Status + " and cannot be redriven"
	case r.Events >= asl.RedriveHistoryLimit:
		return "Execution history event limit exceeded"
	case !now.Before(e.start.AddDate(1, 0, 0)):
		return "Execution has exceeded the max execution time"
	case now.Sub(r.StopDate) > redrivePeriod:
		return "Execution redrivable period exceeded"
	default:
		return ""
	}
}

// RedriveExecution goes on with a standard execution that failed, timed out or
// was stopped, in a run of its own that takes the place of the one that ended.
//
// The run that ended has to be through with its last events, which it hands to
// the log with no lock held. So this looks at the execution, waits for the run
// and then looks again: what a second redrive, a reset or Close did meanwhile
// is refused under the same lock as the new run is stored.
func (p *Provider) RedriveExecution(
	ctx context.Context, in *sfnapi.RedriveExecutionInput,
) (*sfnapi.RedriveExecutionOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkClientToken(in.ClientToken)
	if err != nil {
		return nil, err
	}

	e, err := c.standardOf(deref(in.ExecutionArn))
	if err != nil {
		return nil, err
	}

	run := e.run.Load()
	token := deref(in.ClientToken)

	at, err := p.answerRedrive(c.state, e, run, token)
	if err != nil {
		return nil, err
	}

	if at.IsZero() {
		select {
		case <-run.Done():
		case <-ctx.Done():
			return nil, fmt.Errorf("wait for the execution: %w", ctx.Err())
		case <-p.stopping:
			return nil, errStopping
		}

		at, err = p.redrive(c.state, e, run, token)
		if err != nil {
			return nil, err
		}
	}

	return &sfnapi.RedriveExecutionOutput{RedriveDate: &protocol.Time{Time: at}}, nil
}

// errStopping is the error of a call that Close leaves without a run.
var errStopping = awserr.Internal("the service is shutting down")

// answerRedrive is earlierRedrive for a caller that does not hold the lock.
func (p *Provider) answerRedrive(s *State, e *execution, run *asl.Execution, token string) (time.Time, error) {
	// Before the lock: a run in the middle of a turn answers once it is through.
	r := run.Result()

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.earlierRedrive(e, run, r, token, p.now().UTC())
}

// earlierRedrive is when token redrove e, the zero time when it did not and e
// can be redriven, and otherwise the error a redrive of it gets. run is the run
// of e that is to be redriven, and r what it has come to. The caller holds the
// lock.
func (s *State) earlierRedrive(
	e *execution, run *asl.Execution, r asl.Result, token string, now time.Time,
) (time.Time, error) {
	if s.executions[e.arn] != e {
		return time.Time{}, executionMissing(e.arn)
	}

	if at := e.tokens.dateOf(token, now); !at.IsZero() {
		return at, nil
	}

	// Another redrive was faster, whatever has become of it by now.
	if e.run.Load() != run {
		r = asl.Result{Status: asl.StatusRunning}
	}

	if reason := s.notRedrivable(e, r, now); reason != "" {
		return time.Time{}, sfnapi.NewExecutionNotRedrivable(reason)
	}

	return time.Time{}, nil
}

// redrive starts a run that goes on with run, which has ended, and stores it
// as that of e. It returns when it did, or when token had already.
func (p *Provider) redrive(s *State, e *execution, run *asl.Execution, token string) (time.Time, error) {
	r := run.Result()

	s.mu.Lock()
	defer s.mu.Unlock()

	now := p.now().UTC()

	at, err := s.earlierRedrive(e, run, r, token, now)
	if err != nil || !at.IsZero() {
		return at, err
	}

	// Close closes stopping before it takes the lock of any State, and stops
	// the run it finds once it has: that is the new one, or there is none.
	select {
	case <-p.stopping:
		return time.Time{}, errStopping
	default:
	}

	next, err := run.Redrive(now)

	switch {
	case errors.Is(err, asl.ErrDistributedMap):
		return time.Time{}, awserr.NotImplemented("stepfunctions", "RedriveExecution of a distributed Map")
	case err != nil:
		return time.Time{}, awserr.Internal(err.Error())
	}

	e.run.Store(next)

	if token != "" {
		e.tokens = e.tokens.with(token, now)
	}

	return now, nil
}
