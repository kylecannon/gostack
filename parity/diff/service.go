package main

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

const (
	// account is the account both images give the harness's credentials.
	account = "000000000000"
	// warmTimeout bounds the first call on a side: LocalStack starts DynamoDB
	// Local on it.
	warmTimeout = 2 * time.Minute
)

// harnessService is everything the harness knows about one service, held in
// one place: <svc>.go registers it, and the run, the report, the known files
// and the harness's own tests all read it from services. A new service is
// that file, its cases, and the in-process gostack its tests serve, which
// <svc>_internal_test.go registers (serveGostack), so the harness binary
// imports no gostack package.
type harnessService struct {
	// name is the service name the corpus, the rules and the known file use,
	// and the -services flag selects.
	name string
	// corpus builds the service's cases; nil when it has none, and -services
	// refuses the service.
	corpus func(corpusOptions) *corpus
	// rules is the service's normalization (normalize.go). nil compares every
	// value as sent.
	rules *serviceRules
	// needs names the services the service's cases call besides its own (SNS
	// delivers to SQS): the run warms them before the cases, and the harness's
	// tests serve each from its own in-process gostack.
	needs []string
	// warm is one call that answers once a side serves the service. Before
	// the first case that reaches the service, the run repeats it on each side
	// until it answers (warmUntil); nothing is recorded. nil skips the wait.
	warm func(ctx context.Context, sd *side) error
	// client builds the service's SDK client from the side's aws.Config;
	// nil builds none.
	client func(aws.Config) any
	// options is the Options type of the SDK client that client builds: a call
	// through a client method, which takes functions of *Options, goes to the
	// service registered with that type (serviceOf).
	options reflect.Type
}

// services holds every registered service by name.
var services = map[string]*harnessService{}

// register adds s to services. <svc>.go calls it from a package-level
// declaration, `var _ = register(...)`, since gochecknoinits forbids init.
//
//nolint:unparam // the result is what lets a package-level declaration call it
func register(s *harnessService) *harnessService { return registerIn(services, s) }

// registerIn adds s to m, and panics when m already holds its name or its
// client options type: two files registering one service, or one client, is
// a build mistake, found when the harness starts.
func registerIn(m map[string]*harnessService, s *harnessService) *harnessService {
	if _, ok := m[s.name]; ok {
		panic("parity-diff: service " + s.name + " registered twice")
	}

	for _, have := range m {
		if s.options != nil && have.options == s.options {
			panic("parity-diff: services " + have.name + " and " + s.name + " register one client, " +
				s.options.String())
		}
	}

	m[s.name] = s

	return s
}

// serviceOf is the registered service whose SDK client takes options P, the
// one a call through that client goes to. A client no service registers
// panics, since its calls would otherwise be normalized by another service's
// rules.
func serviceOf[P any]() string {
	want := reflect.TypeFor[P]()

	for name, s := range services {
		if s.options == want {
			return name
		}
	}

	panic("parity-diff: a call through a client of " + want.String() + ", which no harness service registers")
}

// registered is the name of every registered service with a corpus, sorted:
// the -services default.
func registered() []string {
	return slices.Sorted(func(yield func(string) bool) {
		for name, s := range services {
			if s.corpus != nil && !yield(name) {
				return
			}
		}
	})
}

// withNeeds is each named service and every service it needs, transitively,
// once each, sorted.
func withNeeds(names ...string) []string {
	var out []string

	for len(names) > 0 {
		name := names[0]
		names = names[1:]

		if slices.Contains(out, name) {
			continue
		}

		out = append(out, name)
		if s := services[name]; s != nil {
			names = append(names, s.needs...)
		}
	}

	slices.Sort(out)

	return out
}

// warmUntil repeats the warm call of the named service on each side until it
// answers, for up to warmTimeout a side.
func warmUntil(ctx context.Context, name string, a, b *side) error {
	warm := services[name].warm
	if warm == nil {
		return nil
	}

	for _, sd := range []*side{a, b} {
		deadline := time.Now().Add(warmTimeout)

		for {
			err := warm(ctx, sd)
			if err == nil {
				break
			}

			if time.Now().After(deadline) || ctx.Err() != nil {
				return fmt.Errorf("side %s never answered %s's warm-up call: %w", sd.label, name, err)
			}

			select {
			case <-ctx.Done():
			case <-time.After(pollInterval):
			}
		}
	}

	return nil
}

// build is the service's corpus, named by the registration whatever the
// builder set; nil when the service has no corpus.
func (s *harnessService) build(opts corpusOptions) *corpus {
	if s.corpus == nil {
		return nil
	}

	c := s.corpus(opts)
	c.service = s.name

	return c
}

// rulesOf is the named service's rules, nil when it has none.
func rulesOf(name string) *serviceRules {
	if s := services[name]; s != nil {
		return s.rules
	}

	return nil
}
