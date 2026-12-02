package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/smithy-go/middleware"
)

// Exit codes: 0 when every difference is known and every known one still
// differs, 1 when not, 2 when the run could not be made.
const (
	exitDiffers = 1
	exitError   = 2
)

const (
	region = "us-east-1"
	// callTimeout bounds one call, so a stuck server fails the call and not the run.
	callTimeout = time.Minute
	// shownNew is how many new differences the summary names on stdout.
	shownNew = 20
	// shownRanks is how many signatures the summary ranks on stdout.
	shownRanks = 25
	// progressEvery is how many cases pass between progress lines.
	progressEvery = 2000
	// idleConns is the idle connections a side keeps, above any worker count
	// a run uses, so a worker's calls reuse one connection.
	idleConns = 64
	// defaultWorkers is how many cases run at once unless -workers says otherwise.
	defaultWorkers = 4
	// reportDirMode is the report directory's mode.
	reportDirMode = 0o750
)

var (
	errUsage   = errors.New("usage")
	errNoCases = errors.New("no case matches -case")
)

type options struct {
	services  []string
	aImage    string
	bImage    string
	aEndpoint string
	bEndpoint string
	suffix    string
	knownDir  string
	outDir    string
	filter    *regexp.Regexp
	corpus    corpusOptions
	workers   int
}

// partial reports a run over anything but the whole default corpus: a -case or
// -seed filter, or another -generated or -seed-base.
func (o *options) partial() bool {
	return o.filter.String() != "" || o.corpus.seed != 0 ||
		o.corpus.generated != defaultGenerated || o.corpus.seedBase != 1
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	opts, err := parseFlags(args, stderr)
	if err != nil {
		return exitError
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	v, err := execute(ctx, opts, stdout, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "parity-diff: %v\n", err)

		return exitError
	}

	if v.failed() {
		return exitDiffers
	}

	return 0
}

func parseFlags(args []string, stderr io.Writer) (*options, error) {
	fs := flag.NewFlagSet("parity-diff", flag.ContinueOnError)
	fs.SetOutput(stderr)

	opts := &options{}
	selected := fs.String("services", strings.Join(registered(), ","), "comma-separated services to run")
	filter := fs.String("case", "", "run only the cases whose name matches this regexp")

	fs.StringVar(&opts.aImage, "a-image", "", "image for side a (gostack); started in a container")
	fs.StringVar(&opts.bImage, "b-image", "", "image for side b (LocalStack); started in a container")
	fs.StringVar(&opts.aEndpoint, "a-endpoint", "", "endpoint for side a, in place of -a-image")
	fs.StringVar(&opts.bEndpoint, "b-endpoint", "", "endpoint for side b, in place of -b-image")
	fs.StringVar(&opts.suffix, "name-suffix", strconv.Itoa(os.Getpid()),
		"appended to container names, to keep parallel runs apart")
	fs.StringVar(&opts.knownDir, "known", "parity/diff/known", "directory of known/<service>.yaml")
	fs.StringVar(&opts.outDir, "out", "bin/parity-diff", "directory the report is written to")
	fs.IntVar(&opts.workers, "workers", defaultWorkers, "cases run at once")
	fs.IntVar(&opts.corpus.generated, "generated", defaultGenerated, "generated cases per language")
	fs.Uint64Var(&opts.corpus.seedBase, "seed-base", 1, "seed of the first generated case of each language (1 or more)")
	fs.Uint64Var(&opts.corpus.seed, "seed", 0, "run only the generated cases of this seed (0: all)")

	err := fs.Parse(args)
	if err != nil {
		return nil, fmt.Errorf("parse flags: %w", err)
	}

	opts.services = strings.Split(*selected, ",")
	opts.filter, err = regexp.Compile(*filter)

	switch {
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "-case: %v\n", err)
	case (opts.aImage == "") == (opts.aEndpoint == ""), (opts.bImage == "") == (opts.bEndpoint == ""):
		err = errUsage

		_, _ = fmt.Fprintln(stderr, "each side needs exactly one of -X-image and -X-endpoint")
	case opts.workers < 1, opts.workers > idleConns:
		err = errUsage

		_, _ = fmt.Fprintln(stderr, "-workers must be from 1 to 64")
	case opts.corpus.seedBase == 0:
		// -seed 0 means every seed, so a seed of 0 could not be replayed.
		err = errUsage

		_, _ = fmt.Fprintln(stderr, "-seed-base must be 1 or more")
	case opts.suffix == "":
		// Without it two runs name their containers alike, and the second
		// removes the first's.
		err = errUsage

		_, _ = fmt.Fprintln(stderr, "-name-suffix must not be empty")
	default:
	}

	if err != nil {
		return nil, fmt.Errorf("flags: %w", err)
	}

	return opts, nil
}

// execute starts the sides, runs every selected case and writes the report.
// A call that got no answer, a setup that failed on both sides or a container
// that died ends the run with an error: none of them is a comparison.
func execute(ctx context.Context, opts *options, stdout, stderr io.Writer) (*verdict, error) {
	corpora, err := buildCorpora(opts)
	if err != nil {
		return nil, err
	}

	known, err := loadKnown(opts.knownDir, opts.services)
	if err != nil {
		return nil, err
	}

	a, err := openSide(ctx, "a", opts.aImage, opts.aEndpoint, opts.suffix)
	if err != nil {
		return nil, err
	}
	defer a.close(ctx)

	b, err := openSide(ctx, "b", opts.bImage, opts.bEndpoint, opts.suffix)
	if err != nil {
		return nil, err
	}
	defer b.close(ctx)

	info := runInfo{A: a.describe(), B: b.describe(), Succeeded: map[string]int{}}
	for _, c := range corpora {
		info.Services = append(info.Services, c.service)
	}

	ran := map[string]bool{}

	// A run that stops still reports the corpora that finished before it,
	// then fails: their differences are as real as a full run's.
	diffs, runErr := runCorpora(ctx, corpora, [2]*target{a, b}, opts.workers, stderr, &info, ran)
	if runErr != nil {
		info.Stopped = runErr.Error()
	}

	slices.SortFunc(diffs, compareDifferences)

	v := judge(diffs, known, ran)
	v.succeeded = info.Succeeded

	if opts.partial() || runErr != nil {
		v.partial()
	}

	err = writeOutputs(opts.outDir, info, v)
	if err != nil {
		return nil, errors.Join(runErr, err)
	}

	if runErr != nil {
		return nil, runErr
	}

	summarize(stdout, info, v, opts.outDir)

	return v, nil
}

// runCorpora runs each corpus on both targets, counting into info and
// marking each case that ran. When one stops the run, it answers the
// differences of the corpora that finished before it, with the error; only
// their cases are marked.
func runCorpora(
	ctx context.Context, corpora []*corpus, sides [2]*target, workers int, progress io.Writer, info *runInfo,
	ran map[string]bool,
) ([]Difference, error) {
	a, b := sides[0], sides[1]
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var diffs []Difference

	for _, c := range corpora {
		r := &runner{a: a.side, b: b.side, service: c.service, workers: workers, progress: progress, fail: cancel}

		if warm := services[c.service].warm; warm != nil {
			err := warm(runCtx, a.side, b.side)
			if err != nil {
				return diffs, fmt.Errorf("%s: %w", c.service, err)
			}
		}

		found := r.runAll(runCtx, c)

		err := errors.Join(a.alive(ctx), b.alive(ctx))
		if err == nil && runCtx.Err() != nil {
			err = fmt.Errorf("run stopped: %w", context.Cause(runCtx))
		}

		if err != nil {
			return diffs, fmt.Errorf("%s: %w", c.service, err)
		}

		diffs = append(diffs, found...)
		info.Cases += int(r.cases.Load())
		info.Calls += int(r.calls.Load())
		info.Facts += int(r.facts.Load())
		info.Succeeded[c.service] += int(r.succeeded.Load())
		info.Finished = append(info.Finished, c.service)

		for svc := range r.applied {
			if !slices.Contains(info.Applied, svc) {
				info.Applied = append(info.Applied, svc)
			}
		}

		for _, cs := range c.all() {
			ran[cs.Name] = true
		}
	}

	return diffs, nil
}

// buildCorpora builds each selected service's corpus, filtered to the
// selected cases, and keeps those with a case: a corpus the filter emptied is
// neither warmed nor run. A selection of no case is an error, not an empty
// pass.
func buildCorpora(opts *options) ([]*corpus, error) {
	corpora := make([]*corpus, 0, len(opts.services))

	for _, svc := range opts.services {
		reg, ok := services[svc]
		if !ok || reg.corpus == nil {
			return nil, fmt.Errorf("no corpus for service %q", svc)
		}

		c := reg.build(opts.corpus).filter(opts.filter)
		if len(c.cases) > 0 {
			corpora = append(corpora, c)
		}
	}

	if len(corpora) == 0 {
		return nil, fmt.Errorf("%w %q", errNoCases, opts.filter)
	}

	return corpora, nil
}

// target is a side and the container behind it, if the harness started one.
type target struct {
	side      *side
	container *container
}

func openSide(ctx context.Context, label, image, endpoint, suffix string) (*target, error) {
	t := &target{}

	if image != "" {
		c, err := startContainer(ctx, "gostack-parity-diff-"+label+"-"+suffix, image)
		if err != nil {
			return nil, err
		}

		t.container = c
		endpoint = c.endpoint
	}

	t.side = newSide(label, endpoint)

	return t, nil
}

func (t *target) describe() string {
	if c := t.container; c != nil {
		return fmt.Sprintf("%s %s (%s)", c.image, c.imageID, c.name)
	}

	return t.side.endpoint
}

// alive is nil for an endpoint target and for a running container.
func (t *target) alive(ctx context.Context) error {
	if t.container == nil {
		return nil
	}

	return t.container.alive(ctx)
}

func (t *target) close(ctx context.Context) {
	if t.container != nil {
		t.container.remove(ctx)
	}
}

// newSide builds the clients of one endpoint, one per registered service,
// from one aws.Config, which every service's client shares. The SDK's own input validation is removed,
// so an invalid request reaches the server and the two servers' answers are
// what is compared, and retries are off, so every answer is the first. A
// request body goes out with its members sorted (sortedBody). The transport
// keeps a copy of each response for the wire comparison.
func newSide(label, endpoint string) *side {
	// The default transport keeps two idle connections per host. With more
	// workers than that, each call past the second dials anew and the closed
	// connections' TIME_WAIT ports run the local range out.
	transport, _ := http.DefaultTransport.(*http.Transport)
	transport = transport.Clone()
	transport.MaxIdleConns = idleConns
	transport.MaxIdleConnsPerHost = idleConns
	// An operation with no required member has no validation step; Remove
	// then reports not found, which is nothing to remove.
	noValidation := func(stack *middleware.Stack) error {
		_, _ = stack.Initialize.Remove("OperationInputValidation")

		return nil
	}

	cfg := aws.Config{
		Region:           region,
		Credentials:      credentials.NewStaticCredentialsProvider("test", "test", ""),
		BaseEndpoint:     aws.String(endpoint),
		HTTPClient:       &http.Client{Timeout: callTimeout, Transport: capturing{next: transport}},
		RetryMaxAttempts: 1,
		APIOptions:       []func(*middleware.Stack) error{noValidation, addSortedBody},
	}

	sd := &side{label: label, endpoint: endpoint, clients: make(map[string]any, len(services))}
	for name, s := range services {
		if s.client != nil {
			sd.clients[name] = s.client(cfg)
		}
	}

	return sd
}

// runner runs a corpus's cases on both sides. fail stops the run with its
// cause.
type runner struct {
	a, b     *side
	service  string
	workers  int
	progress io.Writer
	fail     context.CancelCauseFunc
	cases    atomic.Int64
	// calls counts side a's calls, and succeeded those that answered without
	// an error. A fact is no call: facts counts them apart.
	calls     atomic.Int64
	succeeded atomic.Int64
	facts     atomic.Int64
	// applied holds each service whose rules normalized a case's calls or
	// facts on side a (Session.applied).
	mu      sync.Mutex
	applied map[string]bool
}

// runAll runs the corpus's first cases in order, the main cases on the
// workers, and the last cases in order.
func (r *runner) runAll(ctx context.Context, c *corpus) []Difference {
	var diffs []Difference

	for _, cs := range c.first {
		diffs = append(diffs, r.runCase(ctx, cs)...)
	}

	work := make(chan *Case)
	results := make(chan []Difference)

	var wg sync.WaitGroup
	for range r.workers {
		wg.Go(func() {
			for cs := range work {
				results <- r.runCase(ctx, cs)
			}
		})
	}

	go func() {
		defer close(work)

		for _, cs := range c.cases {
			if ctx.Err() != nil {
				return
			}

			work <- cs
		}
	}()

	go func() {
		wg.Wait()
		close(results)
	}()

	for d := range results {
		diffs = append(diffs, d...)
	}

	for _, cs := range c.last {
		diffs = append(diffs, r.runCase(ctx, cs)...)
	}

	return diffs
}

// runCase runs one case on both sides at once and compares the calls. A
// call with no answer or a setup that failed on both sides stops the run.
func (r *runner) runCase(ctx context.Context, c *Case) []Difference {
	if ctx.Err() != nil {
		return nil
	}

	sa, sb := newSession(r.a, r.service), newSession(r.b, r.service)

	var a, b []Call

	var wg sync.WaitGroup
	wg.Go(func() { a = sa.run(ctx, c) })
	wg.Go(func() { b = sb.run(ctx, c) })
	wg.Wait()

	err := errors.Join(sa.fatal, sb.fatal)
	if err == nil {
		err = setupFailure(c, sa, sb)
	}

	if err != nil {
		r.fail(fmt.Errorf("case %s: %w", c.Name, err))

		return nil
	}

	n := r.cases.Add(1)

	r.mu.Lock()
	if r.applied == nil {
		r.applied = map[string]bool{}
	}

	maps.Copy(r.applied, sa.applied)
	r.mu.Unlock()

	for _, ca := range a {
		switch {
		case ca.Op == opFact:
			r.facts.Add(1)
		case ca.Answer.Error == nil:
			r.calls.Add(1)
			r.succeeded.Add(1)
		default:
			r.calls.Add(1)
		}
	}

	if n%progressEvery == 0 {
		_, _ = fmt.Fprintf(r.progress, "parity-diff: %s: %d cases\n", r.service, n)
	}

	return compareCalls(c, a, b)
}

func writeOutputs(dir string, info runInfo, v *verdict) error {
	err := os.MkdirAll(dir, reportDirMode)
	if err != nil {
		return fmt.Errorf("report directory: %w", err)
	}

	for name, write := range map[string]func(io.Writer) error{
		"report.md":        func(w io.Writer) error { return writeReport(w, info, v) },
		"differences.json": func(w io.Writer) error { return writeJSON(w, v) },
	} {
		err = writeFile(filepath.Join(dir, name), write)
		if err != nil {
			return err
		}
	}

	return nil
}

func writeFile(path string, write func(io.Writer) error) error {
	f, err := os.Create(path) //nolint:gosec // the path is the harness's own flag
	if err != nil {
		return fmt.Errorf("create %s: %w", path, err)
	}

	err = write(f)
	closeErr := f.Close()

	if err != nil {
		return err
	}

	if closeErr != nil {
		return fmt.Errorf("close %s: %w", path, closeErr)
	}

	return nil
}

// summarize prints the outcome: counts, the ranked signatures of the new
// differences, the first new ones by ID and seed, and the stale entries.
func summarize(w io.Writer, info runInfo, v *verdict, dir string) {
	_, _ = fmt.Fprintf(w, "parity-diff: a %s, b %s: %d cases, %d calls and %d facts per side\n",
		info.A, info.B, info.Cases, info.Calls, info.Facts)
	_, _ = fmt.Fprintf(w, "parity-diff: %d new differences, %d known, %d stale known entries, %d idle\n",
		len(v.New), len(v.Known), len(v.Stale), len(v.Idle))

	for i, r := range ranked(v.New) {
		if i == shownRanks {
			_, _ = fmt.Fprint(w, "  ... and more signatures in the report\n")

			break
		}

		_, _ = fmt.Fprintf(w, "  %5d  %s\n", len(r.Diffs), r.Signature)
	}

	for i, d := range v.New {
		if i == shownNew {
			break
		}

		seed := ""
		if d.Seed != 0 {
			seed = fmt.Sprintf(" seed=%d", d.Seed)
		}

		_, _ = fmt.Fprintf(w, "new: %s%s %s: %s\n", d.ID, seed, d.Op, strings.Join(d.Paths, "; "))
	}

	for _, k := range v.Stale {
		_, _ = fmt.Fprintf(w, "stale: %s (%s): %s\n", k.name(), k.Reason, k.Why)
	}

	for _, k := range v.Idle {
		_, _ = fmt.Fprintf(w, "idle (part of the corpus ran): %s (%s)\n", k.name(), k.Reason)
	}

	_, _ = fmt.Fprintf(w, "parity-diff: report %s\n", filepath.Join(dir, "report.md"))
}
