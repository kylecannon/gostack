package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// bench page writes docs/benchmarks.md from the committed results. It reads
// bench/results/*.json, takes the newest result that measured each service, and
// sets gostack against LocalStack from the figures in those files alone: it runs
// no container and reads no network, so the same files give the same bytes.

const (
	cmdPage = "page"

	defaultResultsDir = "bench/results"
	defaultPageFile   = "docs/benchmarks.md"

	// firstCellSchema is the oldest result schema that holds cells. Schema 1 has
	// the figures of SQS at three concurrencies in a table of its own, and no
	// cell a ratio could be taken over.
	firstCellSchema = schemaV2

	notMeasured = "not measured yet"
)

var errPage = errors.New("page")

// headlineLevels are the concurrencies the per-service tables show.
var headlineLevels = []int{levelLow, levelMid, levelHigh}

// result is a result file the page reads.
type result struct {
	// name is the file name without its extension: <date>-<commit>.
	name string
	rep  report
}

// unusedResult is a file in the results directory the page does not draw on, and
// why.
type unusedResult struct {
	name   string
	reason string
}

// newerThan orders results newest first: by date, then time of day, then commit.
// The name settles two results that agree on all three.
func newerThan(a, b result) int {
	return cmp.Or(
		cmp.Compare(b.rep.Date, a.rep.Date),
		cmp.Compare(b.rep.Time, a.rep.Time),
		cmp.Compare(b.rep.Commit, a.rep.Commit),
		cmp.Compare(a.name, b.name),
	)
}

// measures reports whether the result has gostack cells of the service.
func (r result) measures(service string) bool {
	t, ok := r.rep.target(targetGostack)
	if !ok {
		return false
	}

	return slices.ContainsFunc(t.Cells, func(c cellResult) bool { return c.Spec.Service == service })
}

// pageData is what the page is written from: the newest result of each service,
// the services that have none, and the files that were left out.
type pageData struct {
	// services is every service the bench has a workload for, sorted.
	services []string
	chosen   map[string]result
	// soak is the newest result that holds a soak, when one does.
	soak *result
	// used is the results some service or the soak is drawn from, by name.
	used   []result
	unused []unusedResult
}

// soaks reports whether the result holds a soak of some target that completed a
// segment.
func (r result) soaks() bool {
	return slices.ContainsFunc(r.rep.Targets, func(t targetResult) bool {
		return slices.ContainsFunc(t.Soaks, func(s soakRun) bool { return len(s.Segments) > 0 })
	})
}

// codeServices lists the services the bench has a workload for.
func codeServices() []string {
	seen := map[string]bool{}

	for _, w := range workloads {
		seen[w.Service()] = true
	}

	return slices.Sorted(maps.Keys(seen))
}

// selectResults picks, for each service, the newest of the results that measured
// it, and sorts out the rest as unused.
func selectResults(results []result, skipped []unusedResult, services []string) pageData {
	sorted := slices.SortedFunc(slices.Values(results), newerThan)
	data := pageData{services: services, chosen: map[string]result{}, unused: slices.Clone(skipped)}

	picked := map[string]bool{}

	for _, service := range services {
		// A soak result measures neither the slim image nor anything but the
		// soak's cells, so a service takes one only when nothing else measured it.
		i := slices.IndexFunc(sorted, func(r result) bool { return r.rep.Profile != profileSoak && r.measures(service) })
		if i < 0 {
			i = slices.IndexFunc(sorted, func(r result) bool { return r.measures(service) })
		}

		if i < 0 {
			continue
		}

		data.chosen[service] = sorted[i]
		picked[sorted[i].name] = true
	}

	if i := slices.IndexFunc(sorted, result.soaks); i >= 0 {
		data.soak = &sorted[i]
		picked[sorted[i].name] = true
	}

	for _, r := range sorted {
		switch {
		case picked[r.name]:
			data.used = append(data.used, r)
		case r.soaks():
			data.unused = append(data.unused, unusedResult{r.name, "a newer result holds a soak"})
		case slices.ContainsFunc(services, r.measures):
			data.unused = append(data.unused, unusedResult{r.name, "a newer result holds every service it measured"})
		default:
			data.unused = append(data.unused, unusedResult{r.name, "no cells of a service the bench runs"})
		}
	}

	slices.SortFunc(data.used, func(a, b result) int { return cmp.Compare(a.name, b.name) })
	slices.SortFunc(data.unused, func(a, b unusedResult) int { return cmp.Compare(a.name, b.name) })

	return data
}

// loadResults reads every result file under dir. A file older than the schema
// that holds cells is named in the skipped list, not read.
func loadResults(dir string) ([]result, []unusedResult, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, nil, fmt.Errorf("list %s: %w", dir, err)
	}

	var (
		results []result
		skipped []unusedResult
	)

	for _, path := range paths {
		name := strings.TrimSuffix(filepath.Base(path), ".json")

		schema, err := resultSchema(path)
		if err != nil {
			return nil, nil, err
		}

		if schema < firstCellSchema {
			skipped = append(skipped, unusedResult{name, fmt.Sprintf("schema %d holds no cells", schema)})

			continue
		}

		rep, err := loadReport(path)
		if err != nil {
			return nil, nil, err
		}

		results = append(results, result{name: name, rep: rep})
	}

	return results, skipped, nil
}

// resultSchema reads the schema of a result file. A file that names none is
// schema 1.
func resultSchema(path string) (int, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // a path from the results directory
	if err != nil {
		return 0, fmt.Errorf("read %s: %w", path, err)
	}

	var head struct {
		Schema int `json:"schema"`
	}

	err = json.Unmarshal(raw, &head)
	if err != nil {
		return 0, fmt.Errorf("decode %s: %w", path, err)
	}

	return max(head.Schema, 1), nil
}

// pageMain is `bench page`: it writes the page, or with -check fails when the
// page on disk is not the one the results would write.
func pageMain(args []string, stdout io.Writer) error {
	var (
		resultsDir, out string
		check           bool
	)

	flags := flag.NewFlagSet(cmdPage, flag.ContinueOnError)
	flags.StringVar(&resultsDir, "results", defaultResultsDir, "the directory of result files")
	flags.StringVar(&out, "out", defaultPageFile, "the page to write")
	flags.BoolVar(&check, "check", false, "fail when the page differs from what the results write, and write nothing")

	err := flags.Parse(args)
	if err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}

	results, skipped, err := loadResults(resultsDir)
	if err != nil {
		return err
	}

	link, err := filepath.Rel(filepath.Dir(out), resultsDir)
	if err != nil {
		link = resultsDir
	}

	data := selectResults(results, skipped, codeServices())
	want := data.markdown(filepath.ToSlash(link))

	if check {
		return checkPage(out, want, stdout)
	}

	err = os.WriteFile(out, []byte(want), fileMode)
	if err != nil {
		return fmt.Errorf("write %s: %w", out, err)
	}

	_, err = fmt.Fprintf(stdout, "wrote %s from %d result(s)\n", out, len(data.used))
	if err != nil {
		return fmt.Errorf("write page report: %w", err)
	}

	return nil
}

// checkPage fails when the page on disk is not want.
func checkPage(path, want string, stdout io.Writer) error {
	got, err := os.ReadFile(path) //nolint:gosec // a path the user names
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}

	if string(got) != want {
		return fmt.Errorf("%w: %s differs from what `go run ./bench page` writes; run make benchmarks", errPage, path)
	}

	_, err = fmt.Fprintf(stdout, "%s is current\n", path)
	if err != nil {
		return fmt.Errorf("write page report: %w", err)
	}

	return nil
}

// pairedCell is a gostack cell with the LocalStack cell of the same id. The
// reference is nil when LocalStack has no completed twin.
type pairedCell struct {
	gostack   cellResult
	reference *cellResult
}

// pairCells lists the cells of the service the page compares: gostack's, with
// persistence off and no memory limit, that completed. A persistence-on cell has
// no LocalStack twin to be held against (pairPersistCells holds it against
// localstack-persist), and a limited cell is a stress test.
func pairCells(rep report, service string) []pairedCell {
	g, ok := rep.target(targetGostack)
	if !ok {
		return nil
	}

	l, hasReference := rep.target(targetLocalstack)

	var pairs []pairedCell

	for _, c := range g.Cells {
		if c.Spec.Service != service || c.Problem != "" || c.Spec.persists() || c.Spec.limited() {
			continue
		}

		p := pairedCell{gostack: c}

		if hasReference {
			if ref, found := l.cell(c.ID); found && ref.Problem == "" {
				p.reference = &ref
			}
		}

		pairs = append(pairs, p)
	}

	return pairs
}

// pairPersistCells lists the persistence-on cells of the service that completed,
// each with the localstack-persist cell of the same id. LocalStack Community
// cannot persist, so these are not held against it. A result with no
// localstack-persist target has none: it predates the reference, and the page
// shows no persistence-on comparison for it.
func pairPersistCells(rep report, service string) []pairedCell {
	g, ok := rep.target(targetGostack)
	if !ok {
		return nil
	}

	l, hasReference := rep.target(targetLocalstackPersist)
	if !hasReference {
		return nil
	}

	var pairs []pairedCell

	for _, c := range g.Cells {
		if c.Spec.Service != service || c.Problem != "" || !c.Spec.persists() || c.Spec.limited() {
			continue
		}

		p := pairedCell{gostack: c}

		if ref, found := l.cell(c.ID); found && ref.Problem == "" {
			p.reference = &ref
		}

		pairs = append(pairs, p)
	}

	return pairs
}

// minP99Samples is the timings every run of an operation needs for its p99 to be
// one: with fewer, the nearest-rank p99 is the run's maximum, often the cold first
// request of a fresh container.
const minP99Samples = 100

// p99Reliable reports whether every run had minP99Samples timings. A result
// written before opSpread.MinCount has none, so its p99 reads as a maximum.
func (o opSpread) p99Reliable() bool { return o.MinCount >= minP99Samples }

// pctPick picks the p50 or the p99 of an operation, and says whether the
// percentile is one a comparison may count.
type pctPick struct {
	of    func(opSpread) spread
	valid func(opSpread) bool
}

var (
	p50Of = pctPick{of: func(o opSpread) spread { return o.P50us }, valid: func(opSpread) bool { return true }}
	p99Of = pctPick{of: func(o opSpread) spread { return o.P99us }, valid: opSpread.p99Reliable}
)

// percentileRatio is gostack's percentile of an operation over LocalStack's. It
// reports false unless both targets timed the operation and both medians are
// positive, and, for a p99, both sides had minP99Samples in every run.
func percentileRatio(pick pctPick, got, want opSpread) (float64, bool) {
	if got.Count == 0 || want.Count == 0 || !pick.valid(got) || !pick.valid(want) ||
		!(pick.of(got).Median > 0 && pick.of(want).Median > 0) {
		return 0, false
	}

	return pick.of(got).Median / pick.of(want).Median, true
}

// opRatio is gostack's percentile of one operation of one cell over LocalStack's.
type opRatio struct {
	cell  string
	op    string
	ratio float64
}

// ratios is the ratio of the picked percentile of every operation both targets
// timed in the cell.
func (p pairedCell) ratios(pick pctPick) []opRatio {
	if p.reference == nil {
		return nil
	}

	var out []opRatio

	for _, op := range p.gostack.opNames() {
		got, want := p.gostack.Ops[op], p.reference.Ops[op]
		ratio, ok := percentileRatio(pick, got, want)
		if !ok {
			continue
		}

		out = append(out, opRatio{p.gostack.ID, op, ratio})
	}

	return out
}

// ratioSummary is the headline of a service: the median of the ratios, and
// the cells at each end.
type ratioSummary struct {
	count  int
	median float64
	best   opRatio
	worst  opRatio
}

// summarizeRatios folds the ratios of every paired cell. It reports false when
// there is none, which is when LocalStack was not measured.
func summarizeRatios(pairs []pairedCell, pick pctPick) (ratioSummary, bool) {
	all := make([]opRatio, 0, len(pairs))

	for _, p := range pairs {
		all = append(all, p.ratios(pick)...)
	}

	if len(all) == 0 {
		return ratioSummary{}, false
	}

	slices.SortFunc(all, func(a, b opRatio) int {
		return cmp.Or(cmp.Compare(a.ratio, b.ratio), cmp.Compare(a.cell, b.cell), cmp.Compare(a.op, b.op))
	})

	values := make([]float64, len(all))
	for i, r := range all {
		values[i] = r.ratio
	}

	return ratioSummary{count: len(all), median: median(values), best: all[0], worst: all[len(all)-1]}, true
}

// peakRSS is the highest peak RSS of the cells, for each target.
func peakRSS(pairs []pairedCell) (gostack, reference float64) {
	for _, p := range pairs {
		gostack = max(gostack, p.gostack.PeakRSSBytes.Median)

		if p.reference != nil {
			reference = max(reference, p.reference.PeakRSSBytes.Median)
		}
	}

	return gostack, reference
}

// forService is the report with the cells of one service only, so the flags of
// bench/flags.go, which read a whole report, name that service's cells.
func (r report) forService(service string) report {
	out := r
	out.Targets = make([]targetResult, len(r.Targets))

	for i, t := range r.Targets {
		t.Cells = slices.DeleteFunc(slices.Clone(t.Cells), func(c cellResult) bool { return c.Spec.Service != service })
		out.Targets[i] = t
	}

	return out
}

// markdown renders the page. linkDir is the path from the page to the results
// directory, which the links to the full reports start with.
func (d pageData) markdown(linkDir string) string {
	var b strings.Builder

	d.header(&b, linkDir)
	d.summary(&b)
	d.persistSummary(&b)

	for _, service := range d.services {
		if res, ok := d.chosen[service]; ok {
			serviceSection(&b, service, res, linkDir)
		}
	}

	d.agentic(&b)
	d.soakSection(&b, linkDir)
	b.WriteString("## Micro benchmarks\n\n" +
		"The micro benchmarks of each package are not shown here. A pull request runs them on a CI runner, " +
		"base and head interleaved, and `benchstat` compares the two; the `bench` workflow " +
		"(`.github/workflows/bench.yml`) fails on a regression past its limit at p<0.001 that `bench/accepted.yaml` " +
		"does not hold, measuring a failing time benchmark once more before it fails the job. The limit is tighter " +
		"for the default path of each service (`bench/headline.yaml`) and for memory than for the rest of the " +
		"matrix; `docs/standards.md`, \"Gate tiers\", has the numbers.\n")

	return b.String()
}

func (d pageData) header(b *strings.Builder, linkDir string) {
	b.WriteString("# Benchmarks: gostack against LocalStack\n\n")
	b.WriteString("Generated by `go run ./bench page`. Do not edit.\n\n")
	fmt.Fprintf(b, "Every figure comes from a result file committed under [bench/results](%s/), the newest one that "+
		"measured the service. They are single-host runs, on a developer machine or a CI runner, not a lab "+
		"measurement: another host gives other numbers, and results taken on different hosts are not comparable "+
		"with each other.\n\n", linkDir)
	b.WriteString("A reduction is how much lower gostack's p50 latency is than LocalStack's, as a percentage of " +
		"LocalStack's; a negative reduction means gostack is slower: " +
		"-100.0% is twice LocalStack's p50 and -900.0% ten times. The p99 reduction is computed the same " +
		"way from the p99 latencies. gostack is the " +
		"full image; the slim image is in the full reports. Latency is the median over the runs of a cell, in " +
		"milliseconds. A comparison is one operation of one cell with no memory limit, timed on both targets: " +
		"with persistence off against LocalStack, and with persistence on against localstack-persist, in the section " +
		"after the Summary. The Method column says how the cells of a result were timed.\n\n")

	if len(d.used) > 0 {
		b.WriteString("| Result | Commit | Host | Profile | Method | Services |\n|---|---|---|---|---|---|\n")

		for _, r := range d.used {
			var services []string

			for _, service := range d.services {
				if d.chosen[service].name == r.name {
					services = append(services, service)
				}
			}

			if d.soak != nil && d.soak.name == r.name {
				services = append(services, "soak")
			}

			state := "clean tree"
			if r.rep.Dirty {
				state = "dirty tree"
			}

			fmt.Fprintf(b, "| [`%s`](%s) | `%s` | %s | %s, %s | %s | %s |\n", r.name, resultLink(linkDir, r.name),
				r.rep.Commit, r.rep.Host.Fingerprint, r.rep.Profile, state, r.rep.method(), strings.Join(services, ", "))
		}

		b.WriteString("\n")
	}

	if len(d.unused) > 0 {
		b.WriteString("Not drawn on:\n\n")

		for _, u := range d.unused {
			fmt.Fprintf(b, "- `%s`: %s\n", u.name, u.reason)
		}

		b.WriteString("\n")
	}
}

// resultLink is the link from the page to the full report of a result.
func resultLink(linkDir, name string) string { return linkDir + "/" + name + ".md" }

// summary writes a row for each service the bench has a workload for.
func (d pageData) summary(b *strings.Builder) {
	b.WriteString("## Summary\n\n")
	b.WriteString("A reduction column is the median of the reductions of the comparisons counted beside it, " +
		"then the comparison with the largest reduction and the one with the smallest (Best and Worst). The " +
		"p50 columns use the p50 latencies and the p99 columns the p99 latencies; a comparison where either " +
		"target has no positive p50 (or p99), or has a run with fewer than 100 timings of the operation for its p99, is " +
		"not counted in those columns. A p99 over fewer than 100 timings in some run is that run's maximum and reads " +
		"`max <value>`; a side whose every run had 100 prints its p99 plain even when the other side's reads " +
		"`max`, and the reduction of that comparison is n/a. A result that kept no timing counts shows every p99 as " +
		"`max`, and its Method says so. Peak RSS is the highest peak of any compared cell.\n\n")
	b.WriteString("| Service | Result | p50 reduction, median (comparisons) | Best (p50) | Worst (p50) | " +
		"p99 reduction, median (comparisons) | Best (p99) | Worst (p99) | " +
		"Peak RSS, gostack / LocalStack | Startup, gostack / LocalStack | Idle RSS, gostack / LocalStack |\n")
	b.WriteString("|---|---|---:|---|---|---:|---|---|---:|---:|---:|\n")

	for _, service := range d.services {
		res, ok := d.chosen[service]
		if !ok {
			fmt.Fprintf(b, "| %s | %s |%s\n", service, notMeasured,
				strings.Repeat(" "+noValue+" |", summaryColumns-summaryLeadColumns))

			continue
		}

		pairs := pairCells(res.rep, service)
		typical, best, worst := noValue, noValue, noValue
		typical99, best99, worst99 := noValue, noValue, noValue

		if sum, found := summarizeRatios(pairs, p50Of); found {
			typical = fmt.Sprintf("%s (%d)", reductionText(sum.median), sum.count)
			best, worst = reductionCell(sum.best), reductionCell(sum.worst)
		}

		if sum, found := summarizeRatios(pairs, p99Of); found {
			typical99 = fmt.Sprintf("%s (%d)", reductionText(sum.median), sum.count)
			best99, worst99 = reductionCell(sum.best), reductionCell(sum.worst)
		}

		gostack, reference := peakRSS(pairs)

		fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s / %s | %s | %s |\n",
			service, res.rep.Date, typical, best, worst, typical99, best99, worst99,
			mib(uint64(gostack)), mib(uint64(reference)),
			targetPair(res.rep, startupText), targetPair(res.rep, idleText))
	}

	b.WriteString("\n")
}

// persistsAny reports whether the full profile has a persistence-on cell of
// service. The mixed workload has none, so the persistence-on table leaves it out.
func persistsAny(service string) bool {
	for _, c := range cellsFor(profileFull, target{persistable: true}, service) {
		if c.persists() {
			return true
		}
	}

	return false
}

// persistSummary writes the persistence-on comparison: for each service, gostack's
// persistence-on cells against the same cells on gresau/localstack-persist, the
// image gostack also replaces. A result written before that reference was
// measured has no such cells and its service reads n/a.
func (d pageData) persistSummary(b *strings.Builder) {
	b.WriteString("## Persistence on, against localstack-persist\n\n")
	b.WriteString("LocalStack Community cannot persist, so a persistence-on cell is held against the same cell on " +
		"[gresau/localstack-persist](https://github.com/GreSau/localstack-persist), run with the same `PERSIST_*` " +
		"variable and its data directory on a fresh in-memory volume (tmpfs) for each run, as gostack's is. Reductions " +
		"and the counting rules are those of the Summary above. Every comparison here is a persistence-on cell " +
		"with no memory limit; the persistence-off cells are held against LocalStack. The reference column is " +
		"the image the result recorded. Both products run with `PERSIST_FREQUENCY=1`, because a cell lasts " +
		"2 s and the default save every 10 s would fall outside it; a cell therefore holds at least one save. " +
		"Each product saves when its own rules say a call changed state: gostack does not mark KMS Encrypt " +
		"dirty and localstack-persist does after every call that is not a read, so a read-only cell can save on " +
		"one and not the other. That is each product's behaviour for the same requests, and what the " +
		"comparison measures.\n\n")
	b.WriteString("| Service | Result | Reference | p50 reduction, median (comparisons) | Best (p50) | Worst (p50) | " +
		"p99 reduction, median (comparisons) | Best (p99) | Worst (p99) | Peak RSS, gostack / localstack-persist |\n")
	b.WriteString("|---|---|---|---:|---|---|---:|---|---|---:|\n")

	for _, service := range d.services {
		if !persistsAny(service) {
			continue
		}

		res, ok := d.chosen[service]
		if !ok {
			fmt.Fprintf(b, "| %s | %s |%s\n", service, notMeasured,
				strings.Repeat(" "+noValue+" |", persistColumns-summaryLeadColumns))

			continue
		}

		pairs := pairPersistCells(res.rep, service)
		reference, typical, best, worst := noValue, noValue, noValue, noValue
		typical99, best99, worst99 := noValue, noValue, noValue

		if t, found := res.rep.target(targetLocalstackPersist); found {
			reference = "`" + t.Image + "`"
		}

		if sum, found := summarizeRatios(pairs, p50Of); found {
			typical = fmt.Sprintf("%s (%d)", reductionText(sum.median), sum.count)
			best, worst = reductionCell(sum.best), reductionCell(sum.worst)
		}

		if sum, found := summarizeRatios(pairs, p99Of); found {
			typical99 = fmt.Sprintf("%s (%d)", reductionText(sum.median), sum.count)
			best99, worst99 = reductionCell(sum.best), reductionCell(sum.worst)
		}

		gostack, ref := peakRSS(pairs)

		fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s / %s |\n", service, res.rep.Date, reference,
			typical, best, worst, typical99, best99, worst99, mib(uint64(gostack)), mib(uint64(ref)))
	}

	b.WriteString("\n")
}

const (
	// persistColumns is the number of columns of the persistence-on summary.
	persistColumns = 10

	// summaryColumns is the number of columns of the summary table, and
	// summaryLeadColumns the ones a service with no result fills: its name and
	// the words that say so.
	summaryColumns     = 11
	summaryLeadColumns = 2
)

// reductionText is the p50 or p99 ratio of gostack over LocalStack as the percentage
// by which gostack is faster, to one decimal. A negative value means gostack is
// slower; it is written with an ASCII hyphen-minus, and never as -0.0%. A
// nonzero latency never reads as 100.0%: it is >99.9%.
func reductionText(ratio float64) string {
	text := fmt.Sprintf("%.1f%%", (1-ratio)*percentScale)
	switch {
	case text == "-0.0%":
		return "0.0%"
	case text == "100.0%" && ratio > 0:
		// Rounding must not read as zero latency.
		return ">99.9%"
	}
	return text
}

func reductionCell(r opRatio) string {
	return fmt.Sprintf("%s `%s` %s", reductionText(r.ratio), r.cell, r.op)
}

func startupText(t targetResult) string { return seconds(t.Startup.MS.Median) }

func idleText(t targetResult) string { return mib(uint64(t.Idle.Healthcheck.RSSBytes.Median)) }

// targetPair is a figure of gostack and of LocalStack, as "<gostack> / <LocalStack>".
func targetPair(rep report, figure func(targetResult) string) string {
	text := func(name string) string {
		t, ok := rep.target(name)
		if !ok {
			return noValue
		}

		return figure(*t)
	}

	return text(targetGostack) + " / " + text(targetLocalstack)
}

// serviceSection writes the section of one service: the operations at the
// headline cell of each of its workloads, and the flags of its report.
func serviceSection(b *strings.Builder, service string, res result, linkDir string) {
	fmt.Fprintf(b, "## %s\n\n", service)
	fmt.Fprintf(b, "Result [`%s`](%s), %s. Every other cell is in the full report.\n\n", res.name,
		resultLink(linkDir, res.name), res.rep.Date)

	pairs := pairCells(res.rep, service)

	for _, group := range workloadPairs(pairs) {
		workloadTable(b, group, "LocalStack", "")
	}

	for _, group := range workloadPairs(pairPersistCells(res.rep, service)) {
		workloadTable(b, group, targetLocalstackPersist, ", persistence on")
	}

	serviceFlags(b, service, res.rep)
}

// workloadPairs groups the paired cells by workload, in the order the workloads
// first appear.
func workloadPairs(pairs []pairedCell) [][]pairedCell {
	var groups [][]pairedCell

	for _, p := range pairs {
		sameWorkload := func(g []pairedCell) bool { return g[0].gostack.Spec.Workload == p.gostack.Spec.Workload }

		i := slices.IndexFunc(groups, sameWorkload)
		if i < 0 {
			groups = append(groups, nil)
			i = len(groups) - 1
		}

		groups[i] = append(groups[i], p)
	}

	return groups
}

// withoutLevel is the spec of a cell without its concurrency: the cell its
// workload's other levels are the same as.
func withoutLevel(s cellSpec) string {
	s.Concurrency = 0

	return s.id()
}

// headlineCells are the cells of a workload the page shows: the first cell the
// result lists, at each of the headline concurrencies it has. The first cell is
// the smallest payload and the first value of each of the workload's axes.
func headlineCells(group []pairedCell) []pairedCell {
	key := withoutLevel(group[0].gostack.Spec)

	var cells []pairedCell

	for _, level := range headlineLevels {
		i := slices.IndexFunc(group, func(p pairedCell) bool {
			return p.gostack.Spec.Concurrency == level && withoutLevel(p.gostack.Spec) == key
		})
		if i >= 0 {
			cells = append(cells, group[i])
		}
	}

	return cells
}

// headlineLabel names what the headline cell is, apart from its concurrency.
func headlineLabel(s cellSpec) string {
	var parts []string

	if s.Payload > 0 {
		parts = append(parts, "payload="+payloadName(s.Payload))
	}

	for _, o := range s.Options {
		parts = append(parts, o.Key+"="+o.Value)
	}

	if len(parts) == 0 {
		return "no axis but concurrency"
	}

	return strings.Join(parts, ", ")
}

// workloadTable writes the table of one workload: a row for each operation at
// each headline concurrency, then the peak RSS of those cells.
// reference names the target the rows are held against, and title is what follows
// the workload's name in the heading.
func workloadTable(b *strings.Builder, group []pairedCell, reference, title string) {
	cells := headlineCells(group)
	spec := group[0].gostack.Spec

	fmt.Fprintf(b, "### %s/%s%s\n\n", spec.Service, spec.Workload, title)
	fmt.Fprintf(b, "Headline cell: %s. Concurrency is c.\n\n", headlineLabel(spec))

	own := make([]cellResult, len(cells))
	for i, p := range cells {
		own[i] = p.gostack
	}

	fmt.Fprintf(b, "| Operation | c | gostack p50 | gostack p99 | %s p50 | %s p99 | p50 reduction | "+
		"p99 reduction |\n", reference, reference)
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|\n")

	for _, op := range orderedOps(spec.Service, spec.Workload, own) {
		for _, p := range cells {
			opRow(b, op, p)
		}
	}

	fmt.Fprintf(b, "\n| c | gostack peak RSS | %s peak RSS |\n|---:|---:|---:|\n", reference)

	for _, p := range cells {
		refRSS := noValue
		if p.reference != nil {
			refRSS = mib(uint64(p.reference.PeakRSSBytes.Median))
		}

		fmt.Fprintf(b, "| %d | %s | %s |\n", p.gostack.Spec.Concurrency,
			mib(uint64(p.gostack.PeakRSSBytes.Median)), refRSS)
	}

	b.WriteString("\n")
}

// opRow writes the row of one operation of a cell.
func opRow(b *strings.Builder, op string, p pairedCell) {
	got := p.gostack.Ops[op]
	if got.Count == 0 {
		return
	}

	var want opSpread
	if p.reference != nil {
		want = p.reference.Ops[op]
	}

	fmt.Fprintf(b, "| %s | %d | %s | %s | %s | %s | %s | %s |\n", op, p.gostack.Spec.Concurrency,
		latency(got, got.P50us), p99Latency(got), latency(want, want.P50us), p99Latency(want),
		reductionOf(p50Of, got, want), reductionOf(p99Of, got, want))
}

// reductionOf is the reduction of the picked percentile, or the no-value mark
// when either target has no positive median to compare.
func reductionOf(pick pctPick, got, want opSpread) string {
	ratio, ok := percentileRatio(pick, got, want)
	if !ok {
		return noValue
	}

	return reductionText(ratio)
}

// p99Latency is the p99 of an operation, or "max <value>" when a run had fewer
// than minP99Samples timings and the figure is the run's maximum.
func p99Latency(o opSpread) string {
	text := latency(o, o.P99us)
	if o.Count == 0 || o.p99Reliable() {
		return text
	}

	return "max " + text
}

// latency is a latency of an operation in milliseconds, or n/a when the
// operation was not timed.
func latency(o opSpread, s spread) string {
	if o.Count == 0 {
		return noValue
	}

	return fmt.Sprintf("%.2f", s.Median/microsPerMilli)
}

// serviceFlags writes every flag bench/flags.go raises on the cells of the
// service in its report.
func serviceFlags(b *strings.Builder, service string, rep report) {
	view := rep.forService(service)

	fmt.Fprintf(b, "### Flags: %s\n\n", service)
	b.WriteString("The three things the bench flags, as `bench/flags.go` states them.\n\n")

	slower, noted := view.slowerFlags()

	flagList(b, "A gostack cell ten times slower than LocalStack", slower, "none (or LocalStack was not measured)")

	if len(noted) > 0 {
		b.WriteString("**Noted, not flagged**: a tenth of LocalStack's cycles a second, from cycles that are not the " +
			"same work on both targets.\n\n")
		flagList(b, "Cycles that are not the same work", noted, "")
	}

	flagList(b, "Memory that grows with object size", view.memoryFlags(), "none")
	flagList(b, "CPU while idle", view.idleFlags(), "none")
}

// collapseFlagsAbove is the number of flags in one list above which the page
// folds the list, so a long one does not bury the tables. The count stays in view.
const collapseFlagsAbove = 10

// flagList writes one kind of flag: its title, and each flag under it. A list
// longer than collapseFlagsAbove is folded and says how many it holds.
func flagList(b *strings.Builder, title string, lines []string, none string) {
	if len(lines) <= collapseFlagsAbove {
		fmt.Fprintf(b, "**%s**\n\n", title)
		writeList(b, lines, none)

		return
	}

	fmt.Fprintf(b, "**%s**\n\n<details>\n<summary>%d flags</summary>\n\n", title, len(lines))
	writeList(b, lines, none)
	b.WriteString("</details>\n\n")
}

// agentic writes the agentic workload of each service that has one, on gostack
// and on LocalStack.
func (d pageData) agentic(b *strings.Builder) {
	var rows []string

	for _, service := range d.services {
		res, ok := d.chosen[service]
		if !ok {
			continue
		}

		for _, name := range []string{targetGostack, targetLocalstack} {
			t, found := res.rep.target(name)
			if !found || t.Agentic[service].Cycles == 0 {
				continue
			}

			a := t.Agentic[service]
			rows = append(rows, fmt.Sprintf("| %s | %s | %d | %d | %.2f s | %.1f / %.1f ms | %d | %s | %s |", service, name,
				a.Cycles, a.Concurrency, a.Seconds, a.CycleP50ms, a.CycleP99ms, a.Errors, mib(a.Usage.BaselineRSSBytes),
				mib(a.Usage.PeakRSSBytes)))
		}
	}

	b.WriteString("## Agentic workload\n\n")

	if len(rows) == 0 {
		b.WriteString("No committed result has an agentic workload.\n\n")

		return
	}

	b.WriteString("Cycles of creating, using and deleting a service's resources, at the concurrency shown.\n\n")
	b.WriteString("| Service | Target | Cycles | c | Total time | Cycle p50 / p99 | Errors | RSS before | Peak RSS |\n")
	b.WriteString("|---|---|---:|---:|---:|---:|---:|---:|---:|\n")
	b.WriteString(strings.Join(rows, "\n") + "\n\n")
}

// soakSection writes the soak of the newest result that holds one, for every
// target it soaked.
func (d pageData) soakSection(b *strings.Builder, linkDir string) {
	b.WriteString("## Soak\n\n")

	if d.soak == nil {
		b.WriteString("No committed result has a soak. `bench run -profile soak` runs one.\n\n")

		return
	}

	fmt.Fprintf(b, "Result [`%s`](%s), %s. ", d.soak.name, resultLink(linkDir, d.soak.name), d.soak.rep.Date)
	soakTables(b, d.soak.rep.Targets)
}

// method says how the cells of a report were timed, from what the result
// recorded. A result with c1_min_ops was measured with each worker's first cycle
// left out of the timings (unless no later cycle completed) and a c=1 cell run
// until its slowest operation had that many timings or c1_max_seconds passed;
// with persist_frequency_seconds, only a persistence-off c=1 cell ended that way.
// An older one timed every cycle, ran each cell for cell_seconds, and kept no
// timing counts, so each of its p99s is a run's maximum.
func (r report) method() string {
	if s := r.Settings; s.C1MinOps > 0 {
		if s.PersistFrequency > 0 {
			return fmt.Sprintf("first cycle untimed; c=1 with persistence off to %d timings or %.0f s, "+
				"the rest %.0f s; persistence on saves every %d s",
				s.C1MinOps, s.C1MaxSeconds, s.CellSeconds, s.PersistFrequency)
		}

		return fmt.Sprintf("first cycle untimed; c=1 to %d timings or %.0f s, the rest %.0f s",
			s.C1MinOps, s.C1MaxSeconds, s.CellSeconds)
	}

	return fmt.Sprintf("first cycle timed; every cell %.0f s; no timing counts, so every p99 is a run's maximum",
		r.Settings.CellSeconds)
}
