package main

import (
	"context"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/go-chi/chi/v5"
	"github.com/kylecannon/gostack/internal/service"
)

// harnessService is everything the harness knows about one service, held in
// one place: <svc>.go registers it, and the run, the report, the known files
// and the harness's own tests all read it from services. A new service is
// that file and its cases; no other file names it.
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
	// warm waits until both sides answer, before the first case runs. nil
	// skips the wait.
	warm func(ctx context.Context, a, b *side) error
	// client builds the service's SDK client from the side's aws.Config;
	// nil builds none.
	client func(aws.Config) any
	// gostack builds the service's in-process gostack, for the harness's own
	// tests: newServer serves every registered service's gostack behind one
	// gateway, wired as cmd/gostack's start wires them. nil serves nothing.
	gostack func() gostackServices
}

// gostackServices is what a service needs served in process: its
// registrations, with any service it calls (SNS delivers to SQS), and the
// routes it mounts on the gateway's internal router. A registration two
// services both list is served once.
type gostackServices struct {
	regs     []service.Registration
	internal func(chi.Router)
}

// services holds every registered service by name.
var services = map[string]*harnessService{}

// register adds s to services. <svc>.go calls it from a package-level
// declaration, `var _ = register(...)`, since gochecknoinits forbids init.
//
//nolint:unparam // the result is what lets a package-level declaration call it
func register(s *harnessService) *harnessService { return registerIn(services, s) }

// registerIn adds s to m, and panics when m already holds its name: two
// files registering one service is a build mistake, found when the harness
// starts.
func registerIn(m map[string]*harnessService, s *harnessService) *harnessService {
	if _, ok := m[s.name]; ok {
		panic("parity-diff: service " + s.name + " registered twice")
	}

	m[s.name] = s

	return s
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
