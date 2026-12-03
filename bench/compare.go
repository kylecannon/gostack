package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// The regression gate of the system bench: `bench compare` holds one result
// file against another and fails when a gostack cell got slower or bigger.
//
// A metric regresses when both hold:
//
//   - its median moved the wrong way by more than the limit below, and, for a
//     latency, by at least the absolute floor below, and
//   - the ranges of the runs do not overlap: for a cost, the head's lowest run
//     is above the base's highest; for a throughput, the head's highest run is
//     below the base's lowest.
//
// The second rule keeps a noisy host from failing a build. A change past the
// limit whose ranges overlap is reported as noise and does not fail.
//
// The first-use metric has a different second rule. A time to the first use of
// a key generation spreads from a tenth to three times its median (RSA-2048:
// 15 to 313 ms), so the ranges of two sets of runs overlap whether or not the
// head's key costs twice the base's: five runs a side see the doubling 8% of the
// time and ten or more almost never. That metric holds its runs whole
// (startupResult.SamplesMS) and regresses when the head's runs sit above the
// base's by a rank-sum test (rankSumZ) instead of by disjoint ranges.
//
// Only the gostack and gostack-slim targets are compared, on the cells both
// files hold. LocalStack is a reference and never gates. Results from hosts
// with different fingerprints are not comparable: compare says so and exits 0.
//
// docs/standards.md, "Gate tiers", is the one place that states the limits and
// the tiers; these constants are the values the code applies, and a change to
// one is a change to that section. The ...Matrix limits are those of a cell
// outside bench/headline.yaml; every other limit applies to every cell.
const (
	// limitP50 is how much a p50 latency of a headline cell may rise.
	limitP50 = 0.15
	// limitP99 is how much a p99 latency of a headline cell may rise.
	limitP99 = 0.30
	// limitP50Matrix and limitP99Matrix are the same for the other cells.
	limitP50Matrix = 0.30
	limitP99Matrix = 0.50
	// limitThroughputMatrix is how much the cycles a second of another cell may fall.
	limitThroughputMatrix = 0.30
	// floorP50 is how many milliseconds a p50 latency must also rise by to
	// regress. The results hold latency at 0.01 ms, so at c=1 one tick is a
	// 14% move of a 0.07 ms median.
	floorP50 = 0.05
	// floorP99 is the same for a p99 latency, in milliseconds.
	floorP99 = 0.5
	// limitThroughput is how much the cycles a second of a headline cell may fall.
	limitThroughput = 0.15
	// limitRSS is how much the peak RSS of a cell, or the idle RSS, may rise.
	limitRSS = 0.20
	// limitStartup is how much the time to the ready line may rise.
	limitStartup = 0.25
	// limitFirstUse is how much the median time to a service's first use may rise.
	limitFirstUse = 0.25
	// rankSumLimit is the z score of the rank-sum test past which the head's runs
	// are called slower than the base's. Resampling 150 measured key generations,
	// 30 runs a side give a false alarm for about 1 pair in 215 of equal sets, the
	// order of the 1 in 252 that five runs a side of the disjoint rule give, and
	// a flag for about 90% of doublings and 37% of rises of 50%.
	rankSumLimit = 2.6
	// rankSumTies is what a pair of equal runs adds to the rank-sum statistic.
	rankSumTies = 0.5
	// rankSumDivisor is the 12 in the variance n*m*(n+m+1)/12 of the statistic.
	rankSumDivisor = 12

	maxListed = 25

	// metricStartup names the startup metric, and the cell it is held under.
	metricStartup = "startup"
	// metricFirstUse names the metric of a first-use measurement, held under the
	// cell firstUseCell(service).
	metricFirstUse = "first use"
)

// gated are the targets whose cells gate. LocalStack is reference only.
var gated = map[string]bool{targetGostack: true, targetSlim: true}

// errUsage is the answer to flags that name no pair of files.
var errUsage = errors.New("usage: bench compare -head B.json (-base A.json | -base-dir DIR) [-accepted FILE]")

type metric struct {
	target, cell, name string
	base, head         spread
	// lowerIsBetter is true for latencies, memory and startup, false for throughput.
	lowerIsBetter bool
	limit         float64
	// floor is the least the median must move the wrong way, in the unit of the
	// results file, for the metric to count. Zero means no floor.
	floor float64
	// scale and unit render the numbers.
	scale float64
	unit  string
	// accepted is the entry of the accepted list that holds a regression, and
	// note says why the entries that name a regression do not.
	accepted *acceptedEntry
	note     string
	// runs says that a side ran fewer repetitions than the run asked for, such as
	// "head 4 of 5 runs": the overlap rule was sized for the full count.
	runs string
	// baseRuns and headRuns, when both are set, are the runs behind base and head,
	// and the metric is judged by rankSumZ on them and not by the ranges.
	baseRuns, headRuns []float64
}

// ranked reports whether the metric is judged on its whole runs.
func (m metric) ranked() bool { return len(m.baseRuns) > 0 && len(m.headRuns) > 0 }

// rankSumZ is the Mann-Whitney statistic of the metric's runs as a z score,
// positive when the head's runs sit above the base's: the pairs in which the
// head's run is the larger, against the half of the pairs that chance would give,
// in units of the statistic's standard deviation. The runs are times to the
// microsecond, so ties are rare and carry no correction.
func (m metric) rankSumZ() float64 {
	var wins float64

	for _, h := range m.headRuns {
		for _, b := range m.baseRuns {
			switch {
			case h > b:
				wins++
			case h == b:
				wins += rankSumTies
			default:
			}
		}
	}

	n, k := float64(len(m.baseRuns)), float64(len(m.headRuns))

	return (wins - n*k/half) / math.Sqrt(n*k*(n+k+1)/rankSumDivisor)
}

// rankReach is the largest z the metric's runs can reach: that of every head run
// above every base run. Under rankSumLimit, no head can fail the metric.
func (m metric) rankReach() float64 {
	n, k := float64(len(m.baseRuns)), float64(len(m.headRuns))

	return n * k / half / math.Sqrt(n*k*(n+k+1)/rankSumDivisor)
}

// label is the metric's name with the runs note, for a table. A metric judged on
// its whole runs also says so, with the z score the judgment used.
func (m metric) label() string {
	var notes []string

	if m.runs != "" {
		notes = append(notes, m.runs)
	}

	if m.ranked() {
		notes = append(notes, fmt.Sprintf("rank-sum z = %+.1f", m.rankSumZ()))
	}

	if len(notes) == 0 {
		return m.name
	}

	return m.name + " (" + strings.Join(notes, "; ") + ")"
}

// matches reports whether a system entry of the accepted list names the metric.
func (m metric) matches(e *acceptedEntry) bool {
	return e.Gate == gateSystem && e.Target == m.target && e.Cell == m.cell && e.Metric == m.name
}

// within checks the metric's change against an accepted limit.
func (m metric) within(l limit) string {
	return measured{
		change: m.change() * percentScale, head: m.head.Median / m.scale, unit: m.unit, lowerIsBetter: m.lowerIsBetter,
	}.within(l)
}

type outcome int

const (
	steady outcome = iota
	worse
	noisy
	improved
)

// change is the head's median against the base's, as a fraction.
func (m metric) change() float64 {
	if m.base.Median == 0 {
		return 0
	}

	return (m.head.Median - m.base.Median) / m.base.Median
}

// comparable reports whether both sides measured the metric. A throughput whose
// head is zero was measured: the cell completed no cycle, and that is the
// largest fall there is. A zero cost, or a zero base, was not measured.
func (m metric) comparable() bool {
	return !m.base.zero() && (!m.head.zero() || !m.lowerIsBetter)
}

// judge applies the two rules to a metric.
func (m metric) judge() outcome {
	if m.base.Median == 0 || (m.head.Median == 0 && m.lowerIsBetter) {
		return steady
	}

	// A throughput whose median is zero completed no cycle in most runs: the
	// largest fall there is, and a run or two at the base's level (head 0, 0,
	// 2800) does not make the ranges overlap into noise.
	if m.head.Median == 0 {
		return worse
	}

	change := m.change()
	if !m.lowerIsBetter {
		change = -change
	}

	// A move under the floor is a tick of the clock, not a change.
	if change > 0 && math.Abs(m.head.Median-m.base.Median) < m.floor {
		return steady
	}

	switch {
	case change > m.limit && m.disjointWorse():
		return worse
	case change > m.limit:
		return noisy
	case change < -m.limit && m.disjointBetter():
		return improved
	default:
		return steady
	}
}

// disjointWorse reports whether the head's runs are apart from the base's with the
// head on the worse side: the ranges do not overlap, or, for a metric judged on
// its whole runs, the rank-sum test puts the head past rankSumLimit.
func (m metric) disjointWorse() bool {
	if m.ranked() {
		if m.lowerIsBetter {
			return m.rankSumZ() >= rankSumLimit
		}

		return m.rankSumZ() <= -rankSumLimit
	}

	if m.lowerIsBetter {
		return m.head.Min > m.base.Max
	}

	return m.head.Max < m.base.Min
}

// disjointBetter is the same with the head on the better side.
func (m metric) disjointBetter() bool {
	if m.ranked() {
		if m.lowerIsBetter {
			return m.rankSumZ() <= -rankSumLimit
		}

		return m.rankSumZ() >= rankSumLimit
	}

	if m.lowerIsBetter {
		return m.head.Max < m.base.Min
	}

	return m.head.Min > m.base.Max
}

func (m metric) render(s spread) string {
	return fmt.Sprintf("%.2f %s (%.2f-%.2f)", s.Median/m.scale, m.unit, s.Min/m.scale, s.Max/m.scale)
}

// cellLimits are the limits of the latency and throughput metrics of one cell.
type cellLimits struct {
	p50, p99, throughput float64
}

// limitsOf is the tier of a cell: the tight limits of a headline cell, the looser
// ones of the rest of the matrix.
func limitsOf(cell string) cellLimits {
	if headline.holdsCell(cell) {
		return cellLimits{p50: limitP50, p99: limitP99, throughput: limitThroughput}
	}

	return cellLimits{p50: limitP50Matrix, p99: limitP99Matrix, throughput: limitThroughputMatrix}
}

// metrics lists what is compared on one cell of a gated target.
func cellMetrics(target string, base, head cellResult) []metric {
	limits := limitsOf(base.ID)

	var out []metric

	add := func(name string, b, h spread, lower bool, limit, floor, scale float64, unit string) {
		m := metric{
			target: target, cell: base.ID, name: name, base: b, head: h,
			lowerIsBetter: lower, limit: limit, floor: floor, scale: scale, unit: unit,
		}
		if m.comparable() {
			out = append(out, m)
		}
	}

	// Every operation the base timed, whatever the service: the cell names them.
	for _, name := range base.opNames() {
		b, h := base.Ops[name], head.Ops[name]
		if b.Count == 0 || h.Count == 0 {
			continue
		}

		add(name+" p50", b.P50us, h.P50us, true, limits.p50, floorP50*microsPerMilli, microsPerMilli, "ms")
		add(name+" p99", b.P99us, h.P99us, true, limits.p99, floorP99*microsPerMilli, microsPerMilli, "ms")
	}

	add("throughput", base.CyclesPerSec, head.CyclesPerSec, false, limits.throughput, 0, 1, "cycles/s")
	add("peak RSS", base.PeakRSSBytes, head.PeakRSSBytes, true, limitRSS, 0, bytesPerMiB, "MiB")

	return out
}

// comparison is the result of holding two reports against each other.
type comparison struct {
	compared     int
	metrics      int
	regressions  []metric
	accepted     []metric
	unused       []string
	noise        []metric
	improvements []metric
	missing      []string
	problems     []problem
}

// settle moves each regression the accepted list holds for base..head out of
// the regressions, and notes on the rest why a listed entry did not hold them.
func (cmp *comparison) settle(ctx context.Context, accepted acceptedSet, base, head string) {
	var (
		still    []metric
		matchers = make([]func(*acceptedEntry) bool, 0, len(cmp.regressions))
	)

	for _, m := range cmp.regressions {
		matchers = append(matchers, m.matches)
		v := accepted.judge(ctx, base, head, m.matches, m.within)
		if v.entry != nil {
			m.accepted = v.entry
			cmp.accepted = append(cmp.accepted, m)

			continue
		}

		m.note = v.note
		still = append(still, m)
	}

	cmp.regressions = still
	cmp.unused = accepted.unused(gateSystem, matchers)
}

// runsNote says which side of a cell completed fewer runs than its result asked
// for, or "" when both completed them all. A result asked for the larger of its
// reps setting and the runs it has, completed or failed.
func runsNote(base, head cellResult, baseReps, headReps int) string {
	var sides []string

	for _, s := range []struct {
		name string
		c    cellResult
		reps int
	}{{"base", base, baseReps}, {"head", head, headReps}} {
		if asked := max(s.reps, s.c.Runs+len(s.c.FailedRuns)); s.c.Runs < asked {
			sides = append(sides, fmt.Sprintf("%s %d of %d runs", s.name, s.c.Runs, asked))
		}
	}

	return strings.Join(sides, ", ")
}

// compareTargets holds the gated targets of two results against each other. A
// target only one side has is compared against an empty one, so that what the
// head has alone, or lacks, is a problem and not a silence.
func compareTargets(base, head report) comparison {
	var cmp comparison

	want := expectationOf(base, head)

	for _, name := range slices.Sorted(maps.Keys(gated)) {
		bt, baseHas := base.target(name)
		ht, headHas := head.target(name)

		switch {
		case headHas && !baseHas:
			bt = &targetResult{Name: name}

			fallthrough
		case headHas:
			cmp.addTarget(base, head, *bt, *ht, want)
		case baseHas && want.same:
			cmp.problems = append(cmp.problems, problem{
				target: name, cell: "(target)", what: whatMissing, base: "measured", head: headAbsent, fails: true,
			})
		default:
		}
	}

	return cmp
}

// savesApart is true for a persistence-on cell of two results that saved at
// different intervals: their figures are not the same measurement.
func savesApart(base, head report, c cellResult) bool {
	return c.Spec.persists() && base.Settings.persistFrequency() != head.Settings.persistFrequency()
}

// addTarget holds one gated target of the head against the base's.
func (cmp *comparison) addTarget(base, head report, bt, ht targetResult, want expectation) {
	startup := metric{
		target: bt.Name, cell: metricStartup, name: metricStartup, base: bt.Startup.MS, head: ht.Startup.MS,
		lowerIsBetter: true, limit: limitStartup, scale: msPerSecond, unit: "s",
	}
	idle := metric{
		target: bt.Name, cell: "idle", name: "idle RSS", base: bt.Idle.Healthcheck.RSSBytes,
		head: ht.Idle.Healthcheck.RSSBytes, lowerIsBetter: true, limit: limitRSS, scale: bytesPerMiB, unit: "MiB",
	}

	all := append([]metric{startup, idle}, firstUseMetrics(bt, ht)...)

	cmp.problems = append(cmp.problems, compareProblems(bt, ht, want)...)

	for _, bc := range bt.Cells {
		hc, ok := ht.cell(bc.ID)

		if ok && savesApart(base, head, bc) {
			cmp.missing = append(cmp.missing, bt.Name+" "+bc.ID+" (persistence saves at another frequency)")

			continue
		}

		if !ok || hc.Problem != "" || bc.Problem != "" {
			label := bt.Name + " " + bc.ID
			if !ok && want.removed(bc) {
				label += " (removed from the matrix)"
			}

			cmp.missing = append(cmp.missing, label)

			continue
		}

		cmp.compared++

		note := runsNote(bc, hc, base.Settings.Reps, head.Settings.Reps)

		for _, m := range cellMetrics(bt.Name, bc, hc) {
			m.runs = note
			all = append(all, m)
		}
	}

	for _, hc := range ht.Cells {
		if _, ok := bt.cell(hc.ID); !ok {
			cmp.missing = append(cmp.missing, bt.Name+" "+hc.ID+" (head only)")
		}
	}

	cmp.judge(all)
}

// judge sorts the comparable metrics into regressions, noise and improvements.
func (cmp *comparison) judge(all []metric) {
	for _, m := range all {
		if !m.comparable() {
			continue
		}

		cmp.metrics++

		switch m.judge() {
		case worse:
			cmp.regressions = append(cmp.regressions, m)
		case noisy:
			cmp.noise = append(cmp.noise, m)
		case improved:
			cmp.improvements = append(cmp.improvements, m)
		default:
		}
	}
}

// firstUseMetrics lists the first-use metric of each service the base measured.
// A service the head did not measure has no runs and a zero median, so
// addTarget finds it not comparable and does not count it; the reason is in the
// head's Problems when its measurement failed. Each is a cost judged on its
// whole runs.
func firstUseMetrics(base, head targetResult) []metric {
	out := make([]metric, 0, len(base.FirstUse))

	for _, service := range slices.Sorted(maps.Keys(base.FirstUse)) {
		b, h := base.FirstUse[service], head.FirstUse[service]
		m := metric{
			target: base.Name, cell: firstUseCell(service), name: metricFirstUse, base: b.MS, head: h.MS,
			baseRuns: b.SamplesMS, headRuns: h.SamplesMS, lowerIsBetter: true, limit: limitFirstUse, scale: 1, unit: "ms",
		}

		if m.ranked() && m.rankReach() < rankSumLimit {
			m.runs = fmt.Sprintf("base %d, head %d runs: too few for the rank-sum test to fail it", len(b.SamplesMS),
				len(h.SamplesMS))
		}

		out = append(out, m)
	}

	return out
}

// compareReports writes the comparison and returns errRegression when a gated
// metric regressed past what the accepted list holds. A pair of reports that
// cannot be compared is explained and returns nil.
func compareReports(ctx context.Context, base, head report, accepted acceptedSet, out io.Writer) error {
	var b strings.Builder

	b.WriteString("## System bench compare\n\n")
	fmt.Fprintf(&b, "Base: %s %s (%s profile). Head: %s %s (%s profile).\n\n",
		base.Date, base.Commit, base.Profile, head.Date, head.Commit, head.Profile)

	if base.Host.Fingerprint != head.Host.Fingerprint {
		fmt.Fprintf(&b, "**Not compared.** The results come from different hosts, so a difference would measure the "+
			"host and not the code.\n\n- base: %s\n- head: %s\n", base.Host.Fingerprint, head.Host.Fingerprint)

		return write(out, b.String())
	}

	cmp := compareTargets(base, head)
	cmp.settle(ctx, accepted, base.Commit, head.Commit)

	if cmp.metrics == 0 && len(cmp.problems) == 0 {
		b.WriteString("Nothing to compare: the two results hold no gostack or gostack-slim cell in common.\n")

		if len(cmp.unused) > 0 {
			b.WriteString("\n")
			unusedList(&b, cmp.unused)
		}

		return write(out, b.String())
	}

	fmt.Fprintf(&b, "Host: %s.\n\nCompared %d cells and %d metrics of the gostack targets. %s\n\n",
		head.Host.Fingerprint, cmp.compared, cmp.metrics, compareLimitsText())

	table(&b, "Regressions", cmp.regressions)
	notes(&b, cmp.regressions)
	acceptedTable(&b, cmp.accepted)
	unusedList(&b, cmp.unused)
	table(&b, "Changes past the limit with overlapping ranges (noise, not failing)", cmp.noise)
	table(&b, "Improvements", cmp.improvements)
	problemTable(&b, cmp.problems)

	if len(cmp.missing) > 0 {
		fmt.Fprintf(&b, "### Not compared\n\n%d cells are in only one of the results, or did not run in one of them:\n\n",
			len(cmp.missing))

		for _, id := range cmp.missing[:min(len(cmp.missing), maxListed)] {
			fmt.Fprintf(&b, "- %s\n", id)
		}

		b.WriteString("\n")
	}

	err := write(out, b.String())
	if err != nil {
		return err
	}

	return cmp.verdict()
}

// compareLimitsText states the limits of both tiers, for the head of the comparison.
func compareLimitsText() string {
	return fmt.Sprintf("Limits of the headline cells (bench/headline.yaml) and, after the slash, of the other cells: "+
		"p50 +%.0f%% / +%.0f%%, p99 +%.0f%% / +%.0f%%, throughput -%.0f%% / -%.0f%%; on every cell RSS +%.0f%%, "+
		"startup +%.0f%%, first use +%.0f%%; a latency must also rise by %.2f ms (p50) or %.1f ms (p99); a metric "+
		"fails only when the ranges of the runs do not overlap, and a first use only when a rank-sum test of its "+
		"runs puts the head past z = %.1f.",
		limitP50*percentScale, limitP50Matrix*percentScale, limitP99*percentScale, limitP99Matrix*percentScale,
		limitThroughput*percentScale, limitThroughputMatrix*percentScale, limitRSS*percentScale,
		limitStartup*percentScale, limitFirstUse*percentScale, floorP50, floorP99, rankSumLimit)
}

// verdict is the error of a comparison: a regression, a problem the head has
// and the base does not, or both.
func (cmp *comparison) verdict() error {
	var verdict error

	if n := failing(cmp.problems); n > 0 {
		verdict = fmt.Errorf("%w: %d of %d problems fail, the head has what the base does not", errRunProblem, n,
			len(cmp.problems))
	}

	if len(cmp.regressions) > 0 {
		verdict = errors.Join(verdict, fmt.Errorf("%w: %d of %d metrics", errRegression, len(cmp.regressions), cmp.metrics))
	}

	return verdict
}

func write(out io.Writer, s string) error {
	_, err := io.WriteString(out, s)
	if err != nil {
		return fmt.Errorf("write the comparison: %w", err)
	}

	return nil
}

func table(b *strings.Builder, title string, metrics []metric) {
	fmt.Fprintf(b, "### %s (%d)\n\n", title, len(metrics))

	if len(metrics) == 0 {
		b.WriteString("None.\n\n")

		return
	}

	b.WriteString("| Target | Cell | Metric | Base median (range) | Head median (range) | Change |\n")
	b.WriteString("|---|---|---|---:|---:|---:|\n")

	for _, m := range metrics[:min(len(metrics), maxListed)] {
		fmt.Fprintf(b, "| %s | `%s` | %s | %s | %s | %+.1f%% |\n", m.target, m.cell, m.label(),
			m.render(m.base), m.render(m.head), m.change()*percentScale)
	}

	if len(metrics) > maxListed {
		fmt.Fprintf(b, "\n%d more not listed.\n", len(metrics)-maxListed)
	}

	b.WriteString("\n")
}

// notes lists, under the regressions, why an entry of the accepted list that
// names one of them does not hold it.
func notes(b *strings.Builder, regressions []metric) {
	var listed bool

	for _, m := range regressions {
		if m.note == "" {
			continue
		}

		fmt.Fprintf(b, "- %s `%s` %s: %s\n", m.target, m.cell, m.name, m.note)

		listed = true
	}

	if listed {
		b.WriteString("\n")
	}
}

// unusedList names the entries of the accepted list that hold nothing, with why.
// It says nothing when every entry holds a regression it can.
func unusedList(b *strings.Builder, unused []string) {
	if len(unused) == 0 {
		return
	}

	fmt.Fprintf(b, "### Unused accepted entries (%d)\n\n", len(unused))

	for _, name := range unused {
		fmt.Fprintf(b, "- %s\n", name)
	}

	b.WriteString("\n")
}

// acceptedTable lists the regressions the accepted list holds, with its reason,
// so they stay in sight in every log.
func acceptedTable(b *strings.Builder, metrics []metric) {
	fmt.Fprintf(b, "### Accepted (%d)\n\n", len(metrics))

	if len(metrics) == 0 {
		b.WriteString("None.\n\n")

		return
	}

	b.WriteString("| Target | Cell | Metric | Base median (range) | Head median (range) | Change | Accepted up to | " +
		"Reason |\n")
	b.WriteString("|---|---|---|---:|---:|---:|---:|---|\n")

	for _, m := range metrics {
		fmt.Fprintf(b, "| %s | `%s` | %s | %s | %s | %+.1f%% | %s | %s |\n", m.target, m.cell, m.label(),
			m.render(m.base), m.render(m.head), m.change()*percentScale, m.accepted.limit, m.accepted.label())
	}

	b.WriteString("\n")
}

// compareMain is `bench compare`.
func compareMain(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("compare", flag.ContinueOnError)
	basePath := flags.String("base", "", "the result file to compare against")
	baseDir := flags.String("base-dir", "", "a directory of committed results: the newest with the head's fingerprint")
	headPath := flags.String("head", "", "the result file to check")
	acceptedPath := flags.String("accepted", "", "the accepted-regressions list, such as bench/accepted.yaml")
	baseHeadline := flags.String("base-headline", "", "the base's headline list: a cell it names stays a headline cell")

	err := flags.Parse(args)
	if err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}

	if *headPath == "" || (*basePath == "") == (*baseDir == "") {
		return errUsage
	}

	_, restore, err := withBaseHeadline(*baseHeadline)
	if err != nil {
		return err
	}

	defer restore()

	accepted, err := openAccepted(*acceptedPath)
	if err != nil {
		return err
	}

	return compareFiles(ctx, *basePath, *baseDir, *headPath, accepted, stdout)
}

// compareFiles compares head with the file basePath, or with the newest result
// in baseDir that the host of head can be compared with.
func compareFiles(ctx context.Context, basePath, baseDir, headPath string, accepted acceptedSet,
	out io.Writer,
) error {
	head, err := loadReport(headPath)
	if err != nil {
		return err
	}

	var base report

	if basePath != "" {
		base, err = loadReport(basePath)
		if err != nil {
			return err
		}
	} else {
		var found bool

		base, found, err = newestComparable(ctx, baseDir, headPath, head)
		if err != nil {
			return err
		}

		if !found {
			return write(out, "## System bench compare\n\nNo committed result in "+baseDir+" has the fingerprint of this "+
				"host ("+head.Host.Fingerprint.String()+"), so there is nothing to compare against.\n")
		}
	}

	return compareReports(ctx, base, head, accepted, out)
}

// newestComparable returns the base for head from the results in dir that git
// tracks and that were taken on a host with head's fingerprint. Each cell comes
// from the newest of those results that holds it, so a result of one service
// does not hide the cells of another that an older result has. The date, commit
// and the rest of the base are the newest result's. Newest is by the time
// inside the file, not by file name or modification time. A soak result is the
// base of a soak result only, and of nothing else: it measures no startup, idle
// memory, first use or slim image, which as the newest base would drop them
// from the comparison, and only a soak result holds a soak to compare.
func newestComparable(ctx context.Context, dir, headPath string, head report) (report, bool, error) {
	paths, err := committedResults(ctx, dir)
	if err != nil {
		return report{}, false, err
	}

	headAbs, _ := filepath.Abs(headPath)

	var reports []report

	for _, path := range paths {
		abs, _ := filepath.Abs(path)
		if abs == headAbs {
			continue
		}

		rep, err := loadReport(path)
		if err != nil || rep.Schema < reportSchema || rep.Host.Fingerprint != head.Host.Fingerprint ||
			(rep.Profile == profileSoak) != (head.Profile == profileSoak) {
			continue
		}

		reports = append(reports, rep)
	}

	if len(reports) == 0 {
		return report{}, false, nil
	}

	slices.SortStableFunc(reports, func(a, b report) int { return strings.Compare(b.Time, a.Time) })

	return mergeCells(reports), true, nil
}

// mergeCells takes the first report, the newest, and adds to each of its targets
// the cells that only an older report has, from the newest of them. A cell that
// failed to run counts as missing.
func mergeCells(newestFirst []report) report {
	base := newestFirst[0]
	base.Targets = slices.Clone(base.Targets)

	for i := range base.Targets {
		base.Targets[i].Cells = slices.Clone(base.Targets[i].Cells)
	}

	for _, older := range newestFirst[1:] {
		for _, from := range older.Targets {
			i := slices.IndexFunc(base.Targets, func(t targetResult) bool { return t.Name == from.Name })
			if i < 0 {
				continue
			}

			cells := &base.Targets[i].Cells

			for _, c := range from.Cells {
				if c.Problem != "" {
					continue
				}

				at := slices.IndexFunc(*cells, func(have cellResult) bool { return have.ID == c.ID })

				if at < 0 {
					*cells = append(*cells, c)
				} else if (*cells)[at].Problem != "" {
					(*cells)[at] = c
				}
			}
		}
	}

	return base
}

// committedResults lists the result files git tracks in dir. Outside a git
// checkout it lists every json file there.
func committedResults(ctx context.Context, dir string) ([]string, error) {
	//nolint:gosec // dir is a flag of this tool
	out, err := exec.CommandContext(ctx, "git", "ls-files", "--", dir).Output()
	if err != nil {
		return jsonFiles(dir)
	}

	var paths []string

	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if strings.HasSuffix(line, ".json") {
			paths = append(paths, line)
		}
	}

	return paths, nil
}

func jsonFiles(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", dir, err)
	}

	var paths []string

	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			paths = append(paths, filepath.Join(dir, e.Name()))
		}
	}

	return paths, nil
}
