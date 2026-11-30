package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const (
	// maxRegressionPercent is the limit of a headline cell (bench/headline.yaml)
	// and of every memory unit, on any cell. It is also the floor of detection:
	// findRegressions returns every row past it, and overLimit then applies the
	// tier of each row.
	maxRegressionPercent = 10.0
	// matrixRegressionPercent is the limit of a time unit on a cell that is not a
	// headline cell. A time cell of the matrix at 10% is within what a shared
	// runner moves a benchmark that did not change, so it gates at 25%.
	matrixRegressionPercent = 25.0
	// significance is the p-value a row has to beat to be flagged. benchstat
	// prints p to three decimals, so the gate flags a row only when it
	// prints p=0.000, which is p<0.0005.
	//
	// The gate makes one comparison per benchmark row and unit: 688 in PR
	// #7's run (CI run 44524892109: 14 packages; sec/op, B/op, allocs/op,
	// B/s and custom units). With identical code on both sides, chance
	// alone puts about 34 of them under p<0.05 (688 x 0.05), roughly 17 in
	// the worse direction. A noisy runner that also moves one of those over
	// 10% flags unchanged code: PR #7 at p=0.023 (SQS
	// ReceiveMessage/proto=query/queue=standard/max=10/payload=1MiB, sec/op
	// +11.28%) and PR #6 at p=0.018 (SQS Snapshot/queues=1/messages=100000,
	// lock-ms +16.93%). At p<0.0005 the same 688 comparisons give 688 x
	// 0.0005 = 0.34 chance crossings in either direction, about 0.17 in the
	// worse one, before the 10% filter.
	//
	// n=10 samples a side still reaches it: the smallest p a Mann-Whitney
	// test gives is 2/C(20,10) = 1.08e-5, so a regression that separates
	// the two sides is far inside the threshold. PR #4's RouteDetect/host
	// (+26.83%) printed p=0.000.
	significance    = 0.001
	columnSeparator = "│"
	baseMarker      = "vs base"
	geomeanRow      = "geomean"
	pkgPrefix       = "pkg: "
	unitColumn      = 1 // the text between the first two separators of a header row
	wholePercent    = 100.0
)

// errRegression is returned when a benchmark got slower, or hungrier, than the
// gate allows.
var errRegression = errors.New("benchmark regression")

// errEmptyInput is returned for an empty or missing benchstat file. Nothing was
// compared, so the gate cannot say nothing regressed.
var errEmptyInput = errors.New("gate: benchstat output is empty, so nothing was compared")

// comparisonRow matches a benchstat row that carries a delta: name, the two
// columns, the delta and its p-value. A row without a significant change prints
// "~" and does not match.
var comparisonRow = regexp.MustCompile(`^(\S+)\s.*?([+-]\d+(?:\.\d+)?)%\s+\(p=(\d+(?:\.\d+)?)\s+n=`)

// fromZeroRow matches a row whose change is "?" because the base is zero: name,
// the base value, the head value and the p-value.
var fromZeroRow = regexp.MustCompile(
	`^(\S+)\s+(\S+)(?:\s+±\s+\S+)?\s+(\S+)(?:\s+±\s+\S+)?\s+\?\s+\(p=(\d+(?:\.\d+)?)\s+n=`)

// procsSuffix is the -GOMAXPROCS suffix benchstat keeps on a benchmark name.
var procsSuffix = regexp.MustCompile(`^-\d+$`)

// benchRow is one regressed benchstat row.
type benchRow struct {
	pkg, name, unit string
	delta           float64
	pValue          string
	// shape says a change no percent describes, such as a cost that rose from
	// zero, in place of the percent.
	shape string
}

func (r benchRow) String() string {
	if r.shape != "" {
		return fmt.Sprintf("%s %s %s (p=%s)", r.name, r.unit, r.shape, r.pValue)
	}

	return fmt.Sprintf("%s %s %+.2f%% (p=%s)", r.name, r.unit, r.delta, r.pValue)
}

func (r benchRow) lowerIsBetter() bool {
	return !strings.HasSuffix(r.unit, "/s")
}

// timeUnits are the benchstat units that move with the speed of the runner: the
// ones the matrix limit applies to and a rerun can clear. "B/s" is the byte
// rate, sec/op restated; the others are the custom time metrics of this module's
// benchmarks (the SQS snapshot's lock-ms, the SNS burst's lock and victim
// times, and the count of publishes slower than 10 ms, which the runner's timing
// decides). The list is explicit so that a unit it does not name, such as B/op,
// allocs/op, "alloc/file", "bound-B", "held-B" or a count, is strict on every
// cell and is never rerun: a new custom unit gets the strict rule until it is
// listed here.
var timeUnits = map[string]bool{
	"sec/op": true, "B/s": true,
	"lock-ms": true, "lock-waited-ms": true, "lock-max-us": true, "victim-max-us": true,
	"victim-over-10ms-n": true,
}

func timeUnit(unit string) bool { return timeUnits[unit] }

// benchLimit is the change in percent past which a row of the package pkg named
// name, in unit, fails: maxRegressionPercent for a headline cell and for a unit
// that is not a time unit, matrixRegressionPercent for a time unit on any other
// cell.
func benchLimit(pkg, name, unit string) float64 {
	if !timeUnit(unit) || headline.holdsBench(pkg, name) {
		return maxRegressionPercent
	}

	return matrixRegressionPercent
}

// limit is the change in percent past which this row fails.
func (r benchRow) limit() float64 { return benchLimit(r.pkg, r.name, r.unit) }

// tier says which limit the row had to pass, for the gate's output.
func (r benchRow) tier() string {
	switch {
	case !timeUnit(r.unit):
		return "strict unit"
	case headline.holdsBench(r.pkg, r.name):
		return "headline cell"
	default:
		return "matrix cell"
	}
}

// pastLimit reports whether the row's change is past its limit. A cost that rose
// from zero is past every limit.
func (r benchRow) pastLimit() bool {
	if r.lowerIsBetter() {
		return r.delta > r.limit()
	}

	return r.delta < -r.limit()
}

// timeRow reports whether the row is a time (or throughput) row, which a rerun
// can clear. Memory and every unit not listed in timeUnits are not noise of the
// runner: a rerun never clears them.
func (r benchRow) timeRow() bool { return timeUnit(r.unit) }

// rowKey names a benchmark and unit, apart from the -GOMAXPROCS suffix, so that
// the same row of two runs, even of runners with different CPU counts, compares.
type rowKey struct{ pkg, name, unit string }

func (r benchRow) key() rowKey { return rowKey{pkg: r.pkg, name: stripProcs(r.name), unit: r.unit} }

// stripProcs removes the -GOMAXPROCS suffix from the last element of a name.
func stripProcs(name string) string {
	return procsEnding.ReplaceAllString(name, "")
}

// overLimit keeps the rows past the limit of their tier.
func overLimit(rows []benchRow) []benchRow {
	return slices.DeleteFunc(slices.Clone(rows), func(r benchRow) bool { return !r.pastLimit() })
}

// matches reports whether a benchstat entry names this row. The entry leaves
// out the -GOMAXPROCS suffix, so it holds on a runner with any CPU count, and
// names the package by its import path or its path below the module.
//
// benchstat's output does not say what GOMAXPROCS was: a benchmark's name only
// carries the "-N" when N is above 1. A row that is "host-1024" on a 1-CPU run
// therefore reads the same as "host" on a 1024-CPU run, and the entry for
// "host" takes both. Telling them apart would take the run's GOMAXPROCS, which
// the gate is not given. A runner with 2 or more CPUs is not affected: its rows
// end in "-N" after any such number.
func (r benchRow) matches(e *acceptedEntry) bool {
	if e.Gate != gateBenchstat || e.Unit != r.unit || !e.namesPackage(r.pkg) {
		return false
	}

	return namesBenchmark(r.name, e.Benchmark)
}

// gateMain is `bench gate`: it reads benchstat's text output and fails on a
// regression past the limit of its tier at p < significance that the accepted
// list (-accepted, for the commits -base and -head) does not hold. A headline
// cell (bench/headline.yaml) and a memory unit keep maxRegressionPercent; a time
// unit on any other cell fails past matrixRegressionPercent. Empty input is an
// error: a gate that read nothing has not checked anything.
//
// A time row that fails is measured once more before it fails the run. -rerun-plan
// writes the benchmarks of the failing time rows as a plan for `make bench-ab`,
// and -rerun reads benchstat's output of that rerun: a row passes when the rerun
// measured it and it did not fail again. Rows of any other unit are never rerun,
// and neither is a run with more than maxRerunBenchmarks failing time benchmarks.
//
// -base-headline is the base's headline list. The gate applies the union of it and
// the list built into the binary, so a change cannot loosen its own gate by
// dropping a cell from the list. Every entry of the built-in list whose package the
// input holds has to match a row of it.
func gateMain(ctx context.Context, args []string, in io.Reader, out io.Writer, contains containsFunc) error {
	flags := flag.NewFlagSet("gate", flag.ContinueOnError)
	acceptedPath := flags.String("accepted", "", "the accepted-regressions list, such as bench/accepted.yaml")
	base := flags.String("base", "", "the commit benchstat's base column was measured on")
	head := flags.String("head", "", "the commit benchstat's head column was measured on")
	baseHeadline := flags.String("base-headline", "", "the base's headline list: a cell it names stays a headline cell")
	planPath := flags.String("rerun-plan", "", "write the time benchmarks that failed here, as a plan for make bench-ab "+
		"(<import path> <bench regex> per package); the file is empty when none failed")
	rerunPath := flags.String("rerun", "", "benchstat's output of the rerun of that plan; a failed time row passes "+
		"when the rerun measured it and it did not fail again")

	err := flags.Parse(args)
	if err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}

	own, restore, err := withBaseHeadline(*baseHeadline)
	if err != nil {
		return err
	}

	defer restore()

	accepted, err := openAccepted(*acceptedPath)
	if err != nil {
		return err
	}

	if contains != nil {
		accepted.contains = contains
	}

	first, err := judgeInput(ctx, in, accepted, *base, *head)
	if err != nil {
		return err
	}

	// A gap fails the run, and the regressions are printed first so that a gap does
	// not hide them. No rerun is planned: the run fails whatever the rerun says.
	err = first.headlineGaps(own)
	if err != nil {
		return errors.Join(err, reportGate(first, nil, accepted, out))
	}

	if *planPath != "" {
		err = os.WriteFile(*planPath, []byte(rerunPlan(first.rerunRows())), fileMode)
		if err != nil {
			return fmt.Errorf("write the rerun plan: %w", err)
		}
	}

	if *rerunPath == "" {
		return reportGate(first, nil, accepted, out)
	}

	again, err := readRerun(ctx, *rerunPath, accepted, *base, *head)
	if err != nil {
		return err
	}

	return reportGate(first, &again, accepted, out)
}

// judgeInput reads benchstat's output from in and judges it.
func judgeInput(ctx context.Context, in io.Reader, accepted acceptedSet, base, head string) (judgement, error) {
	text, err := io.ReadAll(in)
	if err != nil {
		return judgement{}, fmt.Errorf("read benchstat output: %w", err)
	}

	if len(bytes.TrimSpace(text)) == 0 {
		return judgement{}, errEmptyInput
	}

	return judgeBenchstat(ctx, text, accepted, base, head)
}

// errEmptyRerun is returned for an empty rerun file: the rerun measured nothing,
// so it cannot clear a row.
var errEmptyRerun = errors.New("gate: the rerun's benchstat output is empty, so nothing was measured again")

// readRerun judges the benchstat output of the rerun the way the first run was
// judged.
func readRerun(ctx context.Context, path string, accepted acceptedSet, base, head string) (judgement, error) {
	text, err := os.ReadFile(path) //nolint:gosec // path is a flag of this tool
	if err != nil {
		return judgement{}, fmt.Errorf("read the rerun's benchstat output: %w", err)
	}

	if len(bytes.TrimSpace(text)) == 0 {
		return judgement{}, errEmptyRerun
	}

	return judgeBenchstat(ctx, text, accepted, base, head)
}

// failure is one row past its limit that the accepted list does not hold, with
// why an entry that names it does not.
type failure struct {
	row  benchRow
	note string
}

func (f failure) String() string {
	text := fmt.Sprintf("%s, past the %g%% limit of a %s", f.row, f.row.limit(), f.row.tier())
	if f.note != "" {
		text += "; " + f.note
	}

	return text
}

// judgement is what one benchstat output says: the rows the accepted list holds,
// the rows past their limit that it does not, and every row the output measured.
type judgement struct {
	held     []string
	failed   []failure
	matchers []func(*acceptedEntry) bool
	// seen holds every benchmark and unit the output has a comparison row for,
	// changed or not: a rerun that has no row for a benchmark did not measure it.
	seen map[rowKey]bool
	// packages and names are what the output holds, for the headline check: the
	// packages it has a "pkg:" line for, and the name of every row of any table.
	packages map[string]bool
	names    []nameRow
}

// nameRow is a row of a benchstat table, as it is printed.
type nameRow struct{ pkg, name string }

// judgeBenchstat reads benchstat's output and splits the rows past their limit
// into those the accepted list holds and the rest.
func judgeBenchstat(ctx context.Context, text []byte, accepted acceptedSet, base, head string) (judgement, error) {
	scan, err := scanBenchstat(bytes.NewReader(text))
	if err != nil {
		return judgement{}, err
	}

	j := judgement{seen: scan.seen, packages: scan.packages, names: scan.names}

	for _, row := range overLimit(scan.found) {
		j.matchers = append(j.matchers, row.matches)
		v := accepted.judge(ctx, base, head, row.matches, measured{
			change: row.delta, unit: row.unit, lowerIsBetter: row.lowerIsBetter(),
		}.within)

		if v.entry != nil {
			j.held = append(j.held, fmt.Sprintf("%s, within %s: %s", row, v.entry.limit, v.entry.label()))

			continue
		}

		j.failed = append(j.failed, failure{row: row, note: v.note})
	}

	return j, nil
}

// timeFailures are the failed rows a rerun can clear.
func (j judgement) timeFailures() []benchRow {
	var rows []benchRow

	for _, f := range j.failed {
		if f.row.timeRow() {
			rows = append(rows, f.row)
		}
	}

	return rows
}

// failedAgain returns the failed row of the judgement for key.
func (j judgement) failedAgain(key rowKey) (failure, bool) {
	for _, f := range j.failed {
		if f.row.key() == key {
			return f, true
		}
	}

	return failure{}, false
}

// errHeadlineGap is returned for a headline entry that matches no row of a package
// the output holds: the benchmark was renamed, or one of its sub-benchmark axes
// was, and the entry now gates nothing.
var errHeadlineGap = errors.New("headline entry matches no row")

// headlineGaps fails on each entry of the list, for a package the output has a
// "pkg:" line for, whose top-level benchmark has a row in the output and that no
// row of the package matches. A package the output does not hold was not compared
// (its test binary did not change), and an entry whose top-level benchmark has no
// row at all was not planned: `bench select` leaves out a top-level benchmark that
// only the head holds, so a pull request that adds or renames one has no row yet.
// Neither is checked.
func (j judgement) headlineGaps(list headlineSet) error {
	var gaps []error

	for _, b := range list.Benchstat {
		held := slices.ContainsFunc(slices.Collect(maps.Keys(j.packages)), func(pkg string) bool {
			return samePackage(b.Package, pkg)
		})
		if !held {
			continue
		}

		top, _, _ := strings.Cut(b.Benchmark, "/")
		planned, named := false, false

		for _, r := range j.names {
			if !samePackage(b.Package, r.pkg) {
				continue
			}

			rowTop, _, _ := strings.Cut(stripProcs(r.name), "/")
			planned = planned || rowTop == top
			named = named || namesBenchmark(r.name, b.Benchmark)
		}

		if planned && !named {
			gaps = append(gaps, fmt.Errorf("%w: %s %s", errHeadlineGap, b.Package, b.Benchmark))
		}
	}

	return errors.Join(gaps...)
}

// maxRerunBenchmarks is the most benchmarks a rerun takes. Noise of a runner
// moves a few cells of a package; a run with more failing benchmarks than this
// has moved a whole matrix, which is the code, and measuring it again would take
// the job's time to confirm it.
const maxRerunBenchmarks = 20

// failingBenchmarks counts the distinct benchmarks of the failing time rows: a
// benchmark that sets SetBytes fails on sec/op and on B/s, and is one to rerun.
func (j judgement) failingBenchmarks() int {
	type benchmark struct{ pkg, name string }

	distinct := map[benchmark]bool{}

	for _, r := range j.timeFailures() {
		distinct[benchmark{pkg: r.pkg, name: stripProcs(r.name)}] = true
	}

	return len(distinct)
}

// tooManyToRerun reports whether more benchmarks failed a time limit than a rerun
// takes.
func (j judgement) tooManyToRerun() bool { return j.failingBenchmarks() > maxRerunBenchmarks }

// rerunRows are the rows the rerun measures again: the failing time rows, or none
// when more than maxRerunBenchmarks benchmarks failed.
func (j judgement) rerunRows() []benchRow {
	if j.tooManyToRerun() {
		return nil
	}

	return j.timeFailures()
}

// rerunPlan is the plan `make bench-ab` reads for the benchmarks of rows: a
// line "<import path> <bench regex>" per package. The regex has one path per
// row, each level of the name anchored and the paths joined with a top-level "|",
// which -bench reads as alternatives: a row runs as its own path, so a row that
// is shallower than another of its package is measured too, which one expression
// per level, as deep as the deepest row, would not do (the shallower row is a
// partial match, and a benchmark that matches its first levels only runs once,
// to find its sub-benchmarks, and prints nothing). A row with cells below it runs
// those too, since -bench limits no level past the last it names.
func rerunPlan(rows []benchRow) string {
	paths := map[string][]string{}

	for _, r := range rows {
		levels := strings.Split(stripProcs(r.name), "/")
		levels[0] = "Benchmark" + levels[0]

		for i, level := range levels {
			levels[i] = anchored([]string{regexp.QuoteMeta(level)})
		}

		paths[r.pkg] = append(paths[r.pkg], strings.Join(levels, "/"))
	}

	var b strings.Builder

	for _, pkg := range slices.Sorted(maps.Keys(paths)) {
		alternatives := paths[pkg]
		slices.Sort(alternatives)

		fmt.Fprintf(&b, "%s %s\n", pkg, strings.Join(slices.Compact(alternatives), "|"))
	}

	return b.String()
}

// reportGate writes what the first run found and, when the failing time rows
// were measured again, what the rerun found, and fails on the rows that are past
// their limit in the end: every memory row of the first run, and each time row
// that the rerun did not clear.
func reportGate(first judgement, again *judgement, accepted acceptedSet, out io.Writer) error {
	var b strings.Builder

	if len(first.held) > 0 {
		fmt.Fprintf(&b, "Accepted (%d):\n  %s\n", len(first.held), strings.Join(first.held, "\n  "))
	}

	// An unused entry is shown and never fails the gate: it holds nothing now.
	if unused := accepted.unused(gateBenchstat, first.matchers); len(unused) > 0 {
		fmt.Fprintf(&b, "Unused accepted entries (%d):\n  %s\n", len(unused), strings.Join(unused, "\n  "))
	}

	final := first.failed
	rerun := again != nil && len(first.rerunRows()) > 0

	switch {
	case rerun:
		final = rerunVerdict(&b, first, *again)
	case len(first.failed) > 0:
		if first.tooManyToRerun() {
			fmt.Fprintf(&b, "%d benchmarks failed a time limit, more than the %d a rerun takes: too many rows to be noise, "+
				"so none is measured again and the first run decides.\n", first.failingBenchmarks(), maxRerunBenchmarks)
		}

		b.WriteString("regressions past their limit at p<0.001 (" + limitsText + "):\n  " + failureLines(first.failed) + "\n")
	default:
	}

	if len(final) == 0 {
		b.WriteString("no benchmark regressed past its limit at p<0.001 (" + limitsText + ") outside the accepted list\n")

		return write(out, b.String())
	}

	if rerun {
		b.WriteString("regressions past their limit after the rerun:\n  " + failureLines(final) + "\n")
	}

	err := write(out, b.String())
	if err != nil {
		return err
	}

	return fmt.Errorf("%w: %d over the limit", errRegression, len(final))
}

// limitsText states the limits, for the gate's output.
var limitsText = fmt.Sprintf("headline cells and every unit that is not a time over %g%%, other time cells over %g%%",
	maxRegressionPercent, matrixRegressionPercent)

func failureLines(failed []failure) string {
	lines := make([]string, 0, len(failed))
	for _, f := range failed {
		lines = append(lines, f.String())
	}

	return strings.Join(lines, "\n  ")
}

// rerunVerdict writes both verdicts, the first run's and the rerun's, and returns
// the failures that stand: a failure of the first run in a unit that is not a
// time, which no rerun clears, and each time failure that the rerun measured and
// found past its limit again, or did not measure.
func rerunVerdict(b *strings.Builder, first, again judgement) []failure {
	fmt.Fprintf(b, "First run, %d past their limit at p<0.001 (%s):\n  %s\n", len(first.failed), limitsText,
		failureLines(first.failed))
	b.WriteString("Rerun of the time benchmarks that failed, the base and the head measured again:\n")

	var standing []failure

	for _, f := range first.failed {
		if !f.row.timeRow() {
			fmt.Fprintf(b, "  not rerun, this unit is strict: %s\n", f.row)

			standing = append(standing, f)

			continue
		}

		key := f.row.key()

		switch rerun, failedAgain := again.failedAgain(key); {
		case failedAgain:
			fmt.Fprintf(b, "  failed again: %s\n", rerun)

			standing = append(standing, rerun)
		case again.seen[key]:
			fmt.Fprintf(b, "  passed: %s in the first run; the rerun has no failure for it (within its %g%% limit, or held by "+
				"an accepted entry)\n", f.row, f.row.limit())
		default:
			fmt.Fprintf(b, "  not measured by the rerun: %s\n", f.row)

			standing = append(standing, failure{row: f.row, note: "the rerun has no row for it, so it did not clear it"})
		}
	}

	return standing
}

// findRegressions returns each benchmark and unit that regressed past
// maxRegressionPercent, the strictest limit; overLimit then applies the limit of
// each row's tier. Units that end in
// "/s" are throughputs, where a drop is the regression; every other unit
// (sec/op, B/op, allocs/op) is a cost, where a rise is. One row carries no
// percent and is a regression all the same: a cost whose base is zero prints
// "?" for its change. A throughput that falls to zero is not found here. Its
// benchmark takes as many times as long for the same work, so its sec/op row
// shows a rise past the 1000% cap that no entry can hold.
func findRegressions(in io.Reader) ([]benchRow, error) {
	scan, err := scanBenchstat(in)
	if err != nil {
		return nil, err
	}

	return scan.found, nil
}

// scanned is what benchstat's output holds: the rows that regressed past the
// strictest limit, every row it compared, the packages it has a "pkg:" line for,
// and the name of every row of any table, compared or not.
type scanned struct {
	found    []benchRow
	seen     map[rowKey]bool
	packages map[string]bool
	names    []nameRow
}

func scanBenchstat(in io.Reader) (scanned, error) {
	scan := benchScan{seen: map[rowKey]bool{}, packages: map[string]bool{}}

	scanner := bufio.NewScanner(in)
	for scanner.Scan() {
		err := scan.line(scanner.Text())
		if err != nil {
			return scanned{}, err
		}
	}

	err := scanner.Err()
	if err != nil {
		return scanned{}, fmt.Errorf("read benchstat output: %w", err)
	}

	return scan.scanned, nil
}

// benchScan reads benchstat's text a line at a time.
type benchScan struct {
	scanned

	pkg, unit string
}

// anyRow matches every benchstat row that compares two columns, changed or not:
// name, then "~" (no significant change), a percent, or "?", and the p-value.
var anyRow = regexp.MustCompile(`^(\S+)\s.*?(?:~|[+-]\d+(?:\.\d+)?%|\?)\s+\(p=\d+(?:\.\d+)?\s+n=`)

// tableRow matches every line of a table that starts with a benchmark's name,
// compared or not: a benchmark only one side holds has no comparison. It leaves
// out the lines before the tables ("goos: linux"), the headers, which start with
// a space or a bar, and the footnotes, which start with a superscript.
var tableRow = regexp.MustCompile(`^([A-Za-z_](?:\S*[^\s:])?)\s+\S`)

func (s *benchScan) line(line string) error {
	if p, ok := strings.CutPrefix(line, pkgPrefix); ok {
		s.pkg = strings.TrimSpace(p)
		s.packages[s.pkg] = true

		return nil
	}

	if match := tableRow.FindStringSubmatch(line); match != nil && match[1] != geomeanRow && s.pkg != "" {
		s.names = append(s.names, nameRow{pkg: s.pkg, name: match[1]})
	}

	if strings.Contains(line, baseMarker) && strings.Contains(line, columnSeparator) {
		s.unit = unitOf(line)

		return nil
	}

	if match := anyRow.FindStringSubmatch(line); match != nil && match[1] != geomeanRow {
		s.seen[rowKey{pkg: s.pkg, name: stripProcs(match[1]), unit: s.unit}] = true
	}

	return s.comparisonRow(line)
}

// comparisonRow reads a row with a change: a percent, or the "?" of a base that
// is zero.
func (s *benchScan) comparisonRow(line string) error {
	if match := fromZeroRow.FindStringSubmatch(line); match != nil {
		return s.fromZero(match)
	}

	match := comparisonRow.FindStringSubmatch(line)
	if match == nil || match[1] == geomeanRow {
		return nil
	}

	delta, err := strconv.ParseFloat(match[2], 64)
	if err != nil {
		return fmt.Errorf("parse delta %q: %w", match[2], err)
	}

	pValue, err := strconv.ParseFloat(match[3], 64)
	if err != nil {
		return fmt.Errorf("parse p-value %q: %w", match[3], err)
	}

	if worse := regressed(s.unit, delta); worse && pValue < significance {
		s.found = append(s.found, benchRow{pkg: s.pkg, name: match[1], unit: s.unit, delta: delta, pValue: match[3]})
	}

	return nil
}

// fromZero judges a row whose change benchstat prints as "?": the base is zero,
// so no percent exists. A cost that rises from zero regresses by more than any
// bound allows; a throughput that rises from zero improved.
func (s *benchScan) fromZero(match []string) error {
	pValue, err := strconv.ParseFloat(match[4], 64)
	if err != nil {
		return fmt.Errorf("parse p-value %q: %w", match[4], err)
	}

	if !isZero(match[2]) || isZero(match[3]) || pValue >= significance || strings.HasSuffix(s.unit, "/s") {
		return nil
	}

	s.found = append(s.found, benchRow{
		pkg: s.pkg, name: match[1], unit: s.unit, delta: math.Inf(1), pValue: match[4], shape: "rose from zero",
	})

	return nil
}

// isZero reports whether a benchstat value, such as "0.000" or "0.00Mi", is zero.
func isZero(value string) bool {
	number, err := strconv.ParseFloat(strings.TrimRightFunc(value, unicode.IsLetter), 64)

	return err == nil && number == 0
}

// unitOf reads the unit from a header row such as "│ sec/op │ sec/op vs base │".
func unitOf(header string) string {
	parts := strings.Split(header, columnSeparator)
	if len(parts) <= unitColumn {
		return ""
	}

	return strings.TrimSpace(parts[unitColumn])
}

func regressed(unit string, delta float64) bool {
	if strings.HasSuffix(unit, "/s") {
		return delta < -maxRegressionPercent
	}

	return delta > maxRegressionPercent
}
