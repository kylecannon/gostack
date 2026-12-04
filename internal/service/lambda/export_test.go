package lambda

import (
	"context"
	"time"
)

// SetTransitionDelay sets how long p's versions stay Pending or InProgress.
func SetTransitionDelay(p *Provider, d time.Duration) {
	p.delay = d
}

// SettleAll ends every transition of p now, through the function its timer
// would run, so a test or benchmark reads the state a transition ends in
// without waiting on the clock, and changes a function again without a
// conflict.
func SettleAll(p *Provider) {
	p.timers.fire()
}

// TaggableARNPattern is the pattern a tag call's Resource must match.
const TaggableARNPattern = taggableARNPattern

// SetConnect makes p reach its container engine through connect.
func SetConnect(p *Provider, connect func(context.Context) (Engine, error)) {
	p.connect = connect
}
