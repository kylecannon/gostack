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

// memoryUnit reports whether a benchstat unit counts memory: bytes or
// allocations a run takes. These units are strict on every cell. The custom
// units of this module's benchmarks that count memory are "alloc/file",
// "bound-B" and "held-B".
func memoryUnit(unit string) bool {
	return unit == "B/op" || unit == "allocs/op" || strings.HasPrefix(unit, "alloc") || strings.HasSuffix(unit, "-B")
}

// benchLimit is the change in percent past which a row of the package pkg named
// name, in unit, fails: maxRegressionPercent for a memory unit and for a headline
// cell, matrixRegressionPercent for a time unit on any other cell.
func benchLimit(pkg, name, unit string) float64 {
	if memoryUnit(unit) || headline.holdsBench(pkg, name) {
		return maxRegressionPercent
	}

	return matrixRegressionPercent
}

// limit is the change in percent past which this row fails.
func (r benchRow) limit() float64 { return benchLimit(r.pkg, r.name, r.unit) }

// tier says which limit the row had to pass, for the gate's output.
func (r benchRow) tier() string {
	switch {
	case memoryUnit(r.unit):
		return "memory"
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
// can clear. Memory is not noise of the runner: a rerun never clears it.
func (r benchRow) timeRow() bool { return !memoryUnit(r.unit) }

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
// measured it and it did not fail again. Memory rows are never rerun.
func gateMain(ctx context.Context, args []string, in io.Reader, out io.Writer, contains containsFunc) error {
	flags := flag.NewFlagSet("gate", flag.ContinueOnError)
	acceptedPath := flags.String("accepted", "", "the accepted-regressions list, such as bench/accepted.yaml")
	base := flags.String("base", "", "the commit benchstat's base column was measured on")
	head := flags.String("head", "", "the commit benchstat's head column was measured on")
	planPath := flags.String("rerun-plan", "", "write the time benchmarks that failed here, as a plan for make bench-ab "+
		"(<import path> <bench regex> per package); the file is empty when none failed")
	rerunPath := flags.String("rerun", "", "benchstat's output of the rerun of that plan; a failed time row passes "+
		"when the rerun measured it and it did not fail again")

	err := flags.Parse(args)
	if err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}

	accepted, err := openAccepted(*acceptedPath)
	if err != nil {
		return err
	}

	if contains != nil {
		accepted.contains = contains
	}

	text, err := io.ReadAll(in)
	if err != nil {
		return fmt.Errorf("read benchstat output: %w", err)
	}

	if len(bytes.TrimSpace(text)) == 0 {
		return errEmptyInput
	}

	first, err := judgeBenchstat(ctx, text, accepted, *base, *head)
	if err != nil {
		return err
	}

	if *planPath != "" {
		err = os.WriteFile(*planPath, []byte(rerunPlan(first.timeFailures())), fileMode)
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
}

// judgeBenchstat reads benchstat's output and splits the rows past their limit
// into those the accepted list holds and the rest.
func judgeBenchstat(ctx context.Context, text []byte, accepted acceptedSet, base, head string) (judgement, error) {
	scan, err := scanBenchstat(bytes.NewReader(text))
	if err != nil {
		return judgement{}, err
	}

	j := judgement{seen: scan.seen}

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

// rerunPlan is the plan `make bench-ab` reads for the benchmarks of rows: a
// line "<import path> <bench regex>" per package, whose regex runs those
// benchmarks. A regex splits on "/" into one expression per level of the name,
// so when the rows of a package differ below the top level, it keeps the names
// each level holds and runs the cells they make together: no more than the rows
// need when one row fails, a few more when several do. A cell with cells below
// it runs those too, since -bench limits no level past the last it names.
func rerunPlan(rows []benchRow) string {
	paths := map[string][][]string{}

	for _, r := range rows {
		path := strings.Split(stripProcs(r.name), "/")
		path[0] = "Benchmark" + path[0]
		paths[r.pkg] = append(paths[r.pkg], path)
	}

	var b strings.Builder

	for _, pkg := range slices.Sorted(maps.Keys(paths)) {
		fmt.Fprintf(&b, "%s %s\n", pkg, levelsRegex(paths[pkg]))
	}

	return b.String()
}

// levelsRegex is the -bench pattern that matches every path: per level, the
// names that level holds in any of them, anchored.
func levelsRegex(paths [][]string) string {
	depth := 0
	for _, p := range paths {
		depth = max(depth, len(p))
	}

	levels := make([]string, 0, depth)

	for i := range depth {
		var names []string

		for _, p := range paths {
			if i < len(p) {
				names = append(names, regexp.QuoteMeta(p[i]))
			}
		}

		slices.Sort(names)
		names = slices.Compact(names)

		if len(names) == 1 {
			levels = append(levels, "^"+names[0]+"$")

			continue
		}

		levels = append(levels, "^(?:"+strings.Join(names, "|")+")$")
	}

	return strings.Join(levels, "/")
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

	switch {
	case again != nil && len(first.timeFailures()) > 0:
		final = rerunVerdict(&b, first, *again)
	case len(first.failed) > 0:
		b.WriteString("regressions past their limit at p<0.001 (" + limitsText + "):\n  " + failureLines(first.failed) + "\n")
	default:
	}

	if len(final) == 0 {
		b.WriteString("no benchmark regressed past its limit at p<0.001 (" + limitsText + ") outside the accepted list\n")

		return write(out, b.String())
	}

	if again != nil && len(first.timeFailures()) > 0 {
		b.WriteString("regressions past their limit after the rerun:\n  " + failureLines(final) + "\n")
	}

	err := write(out, b.String())
	if err != nil {
		return err
	}

	return fmt.Errorf("%w: %d over the limit", errRegression, len(final))
}

// limitsText states the limits, for the gate's output.
var limitsText = fmt.Sprintf("headline cells and memory over %g%%, other time cells over %g%%",
	maxRegressionPercent, matrixRegressionPercent)

func failureLines(failed []failure) string {
	lines := make([]string, 0, len(failed))
	for _, f := range failed {
		lines = append(lines, f.String())
	}

	return strings.Join(lines, "\n  ")
}

// rerunVerdict writes both verdicts, the first run's and the rerun's, and returns
// the failures that stand: a memory failure of the first run, which no rerun
// clears, and each time failure that the rerun measured and found past its limit
// again, or did not measure.
func rerunVerdict(b *strings.Builder, first, again judgement) []failure {
	fmt.Fprintf(b, "First run, %d past their limit at p<0.001 (%s):\n  %s\n", len(first.failed), limitsText,
		failureLines(first.failed))
	b.WriteString("Rerun of the time benchmarks that failed, the base and the head measured again:\n")

	var standing []failure

	for _, f := range first.failed {
		if !f.row.timeRow() {
			fmt.Fprintf(b, "  not rerun, memory is strict: %s\n", f.row)

			standing = append(standing, f)

			continue
		}

		key := f.row.key()

		switch rerun, failedAgain := again.failedAgain(key); {
		case failedAgain:
			fmt.Fprintf(b, "  failed again: %s\n", rerun)

			standing = append(standing, rerun)
		case again.seen[key]:
			fmt.Fprintf(b, "  passed: %s in the first run; the rerun is not past its %g%% limit\n", f.row, f.row.limit())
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
// strictest limit, and every row it compared.
type scanned struct {
	found []benchRow
	seen  map[rowKey]bool
}

func scanBenchstat(in io.Reader) (scanned, error) {
	scan := benchScan{seen: map[rowKey]bool{}}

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

	return scanned{found: scan.found, seen: scan.seen}, nil
}

// benchScan reads benchstat's text a line at a time.
type benchScan struct {
	pkg, unit string
	found     []benchRow
	seen      map[rowKey]bool
}

// anyRow matches every benchstat row that compares two columns, changed or not:
// name, then "~" (no significant change), a percent, or "?", and the p-value.
var anyRow = regexp.MustCompile(`^(\S+)\s.*?(?:~|[+-]\d+(?:\.\d+)?%|\?)\s+\(p=\d+(?:\.\d+)?\s+n=`)

func (s *benchScan) line(line string) error {
	if p, ok := strings.CutPrefix(line, pkgPrefix); ok {
		s.pkg = strings.TrimSpace(p)

		return nil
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
