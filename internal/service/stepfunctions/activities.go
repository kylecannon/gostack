package stepfunctions

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kylecannon/gostack/internal/account"
	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

// activity is an activity: the tasks its Task states handed it, oldest first,
// wait there for a poller's GetActivityTask. Its tasks are not persisted, as
// executions are not.
type activity struct {
	ARN     string    `json:"arn"`
	Name    string    `json:"name"`
	Created time.Time `json:"created"`

	tasks []*asl.ActivityTask
	// wake is closed, and replaced, when a task arrives or the activity goes,
	// releasing every GetActivityTask waiting on it.
	wake chan struct{}
}

// signal releases the pollers waiting for a task of a.
func (a *activity) signal() {
	close(a.wake)
	a.wake = make(chan struct{})
}

// activityPoll is how long GetActivityTask waits for a task, as LocalStack's
// _pull_activity_task does.
const activityPoll = 60 * time.Second

// activityARNPattern is LocalStack's _ACTIVITY_ARN_REGEX.
var activityARNPattern = regexp.MustCompile(`^arn:` + partitions +
	`:states:[a-z0-9-]+:[0-9]{12}:activity:[a-zA-Z0-9-_\.]{1,80}$`)

func checkActivityARN(arn string) error {
	if !activityARNPattern.MatchString(arn) {
		return invalidARN(arn)
	}

	return nil
}

// checkActivityName refuses a name AWS's CreateActivity documents as not
// valid: empty or past 80 characters, or with white space, brackets,
// wildcards, special or control characters.
func checkActivityName(name string) error {
	bad := utf8.RuneCountInString(name) < 1 || utf8.RuneCountInString(name) > maxNameLength ||
		strings.ContainsFunc(name, func(r rune) bool {
			return strings.ContainsRune(" <>{}[]?*\"#%\\^|~`$&,;:/", r) || r < 0x20 || (r >= 0x7f && r < 0xa0)
		})
	if bad {
		return sfnapi.NewInvalidName("Invalid Name: '" + name + "'")
	}

	return nil
}

func activityMissing(arn string) error {
	return sfnapi.NewActivityDoesNotExist("Activity Does Not Exist: '" + arn + "'")
}

// CreateActivity creates an activity, or answers with the one of that name.
func (p *Provider) CreateActivity(
	ctx context.Context, in *sfnapi.CreateActivityInput,
) (*sfnapi.CreateActivityOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	name := deref(in.Name)

	err = checkActivityName(name)
	if err != nil {
		return nil, err
	}

	arn := "arn:" + account.Partition(c.region) + ":states:" + c.region + ":" + c.account + ":activity:" + name

	s := c.state
	s.taskMu.Lock()
	defer s.taskMu.Unlock()

	a := s.activities[arn]
	if a == nil {
		a = &activity{ARN: arn, Name: name, Created: p.now().UTC(), wake: make(chan struct{})}
		s.activities[arn] = a
		s.activityOrder = append(s.activityOrder, arn)
	}

	return &sfnapi.CreateActivityOutput{ActivityArn: new(a.ARN), CreationDate: &protocol.Time{Time: a.Created}}, nil
}

// DeleteActivity deletes an activity; one that is not there is no error.
func (p *Provider) DeleteActivity(
	ctx context.Context, in *sfnapi.DeleteActivityInput,
) (*sfnapi.DeleteActivityOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.ActivityArn)

	err = checkActivityARN(arn)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.taskMu.Lock()
	defer s.taskMu.Unlock()

	if a := s.activities[arn]; a != nil {
		delete(s.activities, arn)
		s.activityOrder = slices.DeleteFunc(s.activityOrder, func(o string) bool { return o == arn })
		a.signal()
	}

	return &sfnapi.DeleteActivityOutput{}, nil
}

// DescribeActivity answers with an activity.
func (p *Provider) DescribeActivity(
	ctx context.Context, in *sfnapi.DescribeActivityInput,
) (*sfnapi.DescribeActivityOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.ActivityArn)

	err = checkActivityARN(arn)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.taskMu.Lock()
	defer s.taskMu.Unlock()

	a := s.activities[arn]
	if a == nil {
		return nil, activityMissing(arn)
	}

	return &sfnapi.DescribeActivityOutput{
		ActivityArn: new(a.ARN), Name: new(a.Name), CreationDate: &protocol.Time{Time: a.Created},
		EncryptionConfiguration: &sfnapi.EncryptionConfiguration{Type: new("AWS_OWNED_KEY")},
	}, nil
}

// ListActivities answers with the activities in the order they were created,
// a page at a time.
func (p *Provider) ListActivities(
	ctx context.Context, in *sfnapi.ListActivitiesInput,
) (*sfnapi.ListActivitiesOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	err = checkPaging(in.MaxResults, in.NextToken)
	if err != nil {
		return nil, err
	}

	s := c.state
	s.taskMu.Lock()

	items := make([]sfnapi.ActivityListItem, 0, len(s.activityOrder))
	for _, arn := range s.activityOrder {
		a := s.activities[arn]
		items = append(items, sfnapi.ActivityListItem{
			ActivityArn: new(a.ARN), Name: new(a.Name), CreationDate: &protocol.Time{Time: a.Created},
		})
	}

	s.taskMu.Unlock()

	items, next := page(items, func(i sfnapi.ActivityListItem) string { return *i.ActivityArn },
		in.NextToken, pageSize(in.MaxResults))

	return &sfnapi.ListActivitiesOutput{Activities: items, NextToken: next}, nil
}

// GetActivityTask hands the oldest task of an activity to a poller, waiting
// up to a minute for one. It answers with no task when none came.
func (p *Provider) GetActivityTask(
	ctx context.Context, in *sfnapi.GetActivityTaskInput,
) (*sfnapi.GetActivityTaskOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.ActivityArn)

	err = checkActivityARN(arn)
	if err != nil {
		return nil, err
	}

	expired := make(chan struct{})
	stop := p.timers.After(activityPoll, func() { close(expired) })

	defer stop()

	for first := true; ; first = false {
		// A select that took wake may have had the caller gone too: a task
		// taken now would go to nobody and wait out its timeout.
		if ctx.Err() != nil {
			return &sfnapi.GetActivityTaskOutput{}, nil
		}

		t, wake, ok := c.state.takeTask(arn)

		switch {
		case !ok && first:
			return nil, activityMissing(arn)
		case !ok:
			return &sfnapi.GetActivityTaskOutput{}, nil
		case t != nil:
			t.Start(in.WorkerName)

			return &sfnapi.GetActivityTaskOutput{TaskToken: new(t.Token), Input: new(t.Input)}, nil
		}

		select {
		case <-wake:
		case <-expired:
			return &sfnapi.GetActivityTaskOutput{}, nil
		case <-ctx.Done():
			return &sfnapi.GetActivityTaskOutput{}, nil
		case <-p.stopping:
			return &sfnapi.GetActivityTaskOutput{}, nil
		}
	}
}

// takeTask takes the oldest task of the activity arn, or the channel that
// signals the next one when it has none. ok is false when there is no such
// activity.
func (s *State) takeTask(arn string) (*asl.ActivityTask, <-chan struct{}, bool) {
	s.taskMu.Lock()
	defer s.taskMu.Unlock()

	a := s.activities[arn]
	if a == nil {
		return nil, nil, false
	}

	if len(a.tasks) == 0 {
		return nil, a.wake, true
	}

	t := a.tasks[0]
	a.tasks[0] = nil
	a.tasks = a.tasks[1:]

	return t, nil, true
}

// Schedule hands t to the pollers of its activity in the execution's account
// and region, until the returned function takes it back.
func (h host) Schedule(t *asl.ActivityTask) (func(), bool) {
	s := h.p.states.Get(h.account, h.region)

	s.taskMu.Lock()
	defer s.taskMu.Unlock()

	a := s.activities[t.ARN]
	if a == nil {
		return nil, false
	}

	a.tasks = append(a.tasks, t)
	a.signal()

	return func() {
		s.taskMu.Lock()
		defer s.taskMu.Unlock()

		a.tasks = slices.DeleteFunc(a.tasks, func(o *asl.ActivityTask) bool { return o == t })
	}, true
}
