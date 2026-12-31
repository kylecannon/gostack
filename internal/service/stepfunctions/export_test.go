package stepfunctions

// AwaitExecution blocks until the execution arn of account and region has
// ended, or returns at once when there is no such execution.
func AwaitExecution(p *Provider, account, region, arn string) {
	s := p.states.Get(account, region)

	s.mu.Lock()
	e := s.executions[arn]
	s.mu.Unlock()

	if e != nil {
		<-e.run.Load().Done()
	}
}

// QueuedActivityTasks is how many tasks wait on the activity arn of account
// and region for a poller.
func QueuedActivityTasks(p *Provider, account, region, arn string) int {
	s := p.states.Get(account, region)

	s.taskMu.Lock()
	defer s.taskMu.Unlock()

	if a := s.activities[arn]; a != nil {
		return len(a.tasks)
	}

	return 0
}

// RegisteredTokens is how many task tokens, and executions holding tokens,
// the account and region keep for SendTask* calls.
func RegisteredTokens(p *Provider, account, region string) (tokens, executions int) {
	s := p.states.Get(account, region)

	s.taskMu.Lock()
	defer s.taskMu.Unlock()

	return len(s.tokens), len(s.execTokens)
}
