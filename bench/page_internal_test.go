package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	committedV1 = "results/2026-11-18-bc1968c.json"
	committedV3 = "results/2026-11-18-3971cef.json"

	// The three results of the selection tests, by the file name each has.
	nameOlder   = "2026-11-17-bbb2222"
	nameSameDay = "2026-11-18-ccc3333"
	nameNewest  = "2026-11-18-aaa1111"

	zeroReduction = "0.0%"
)

// s3PageReport is a schema 3 result of the S3 objects workload: gostack's put at
// the given p50 and LocalStack's at the other, on three concurrencies. Every get
// is 100 us on both. Beside them gostack has a persistence-on cell and a cell
// under a memory limit, which the page leaves out.
func s3PageReport(date, clock, commit string, gostackPut, localstackPut float64) report {
	gostack, localstack := make([]cellResult, 0, 5), make([]cellResult, 0, 3)

	for _, level := range []int{levelLow, levelMid, levelHigh} {
		spec := objectsCell(s3Payload64KiB, "", level)
		gostack = append(gostack, s3Cell(spec, gostackPut, 100, 40*bytesPerMiB, 50*bytesPerMiB))
		localstack = append(localstack, s3Cell(spec, localstackPut, 100, 200*bytesPerMiB, 250*bytesPerMiB))
	}

	persisting := objectsCell(s3Payload64KiB, persistEnvS3, levelLow)
	limited := objectsCell(s3Payload64KiB, "", levelLow)
	limited.Memory = "1g"

	gostack = append(gostack,
		s3Cell(persisting, 1_000_000, 100, 40*bytesPerMiB, 50*bytesPerMiB),
		s3Cell(limited, 1_000_000, 100, 40*bytesPerMiB, 50*bytesPerMiB))

	return report{
		Schema: reportSchema, Date: date, Time: clock, Commit: commit, Profile: profileFull,
		Host: hostInfo{Fingerprint: hostA},
		Targets: []targetResult{
			{
				Name: targetGostack, Cells: gostack, Startup: startupResult{MS: around(200)},
				Idle:    idleResult{Healthcheck: idleVariant{RSSBytes: around(5 * bytesPerMiB)}},
				Agentic: map[string]agenticRun{serviceS3: {Cycles: 200, Concurrency: 16, Seconds: 0.5, CycleP50ms: 30}},
			},
			{
				Name: targetLocalstack, Cells: localstack, Startup: startupResult{MS: around(2000)},
				Idle:    idleResult{Healthcheck: idleVariant{RSSBytes: around(90 * bytesPerMiB)}},
				Agentic: map[string]agenticRun{serviceS3: {Cycles: 200, Concurrency: 16, Seconds: 5, CycleP50ms: 250}},
			},
		},
	}
}

// writeResult writes a result file as bench run does, named <date>-<commit>.json.
func writeResult(t *testing.T, dir string, rep report) {
	t.Helper()

	raw, err := json.MarshalIndent(rep, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, rep.Date+"-"+rep.Commit+".json"), raw, fileMode))
}

func renderResults(t *testing.T, dir string) string {
	t.Helper()

	results, skipped, err := loadResults(dir)
	require.NoError(t, err)

	return selectResults(results, skipped, codeServices()).markdown("../bench/results")
}

func Test_page_lists_a_service_with_no_result_as_not_measured(t *testing.T) {
	dir := t.TempDir()
	writeResult(t, dir, s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 1000, 2000))

	page := renderResults(t, dir)

	assert.Contains(t, page, "| s3 | 2026-11-18 | 25.0% (6) |")
	assert.Contains(t, page, "| sqs | not measured yet |"+strings.Repeat(" n/a |", 9)+"\n")
	assert.Contains(t, page, "| dynamodb | not measured yet | n/a |")
	assert.NotContains(t, page, "## sqs", "a service with no result has no section")
	assert.Contains(t, page, "## s3\n")

	// A directory with no result says so for every service, and still renders.
	empty := renderResults(t, t.TempDir())
	assert.Contains(t, empty, "| s3 | not measured yet | n/a |")
	assert.Contains(t, empty, "No committed result has an agentic workload.")
}

func Test_page_headline_is_the_median_of_the_p50_reductions_with_the_cells_at_each_end(t *testing.T) {
	dir := t.TempDir()
	// put is 0.5 of LocalStack's at every level and get is 1.0, so six ratios.
	writeResult(t, dir, s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 1000, 2000))

	page := renderResults(t, dir)

	assert.Contains(t, page, "| s3 | 2026-11-18 | 25.0% (6) | 50.0% `s3/objects/persist=off/payload=64KiB/c=1` put | "+
		"0.0% `s3/objects/persist=off/payload=64KiB/c=64` get | 25.0% (6) | "+
		"50.0% `s3/objects/persist=off/payload=64KiB/c=1` put | "+
		"0.0% `s3/objects/persist=off/payload=64KiB/c=64` get | 50.0 MiB")
	assert.Contains(t, page, "| 50.0 MiB / 250.0 MiB | 0.20 s / 2.00 s | 5.0 MiB / 90.0 MiB |",
		"peak RSS, startup and idle RSS of both targets, from the compared cells only")

	// The persistence-on cell and the limited cell are in no comparison: they
	// would put -49900.0% in the worst column and make eight ratios. The flags still
	// hold the persistence-on cell against LocalStack's cell without it.
	assert.NotContains(t, page, "-49900.0%")
	assert.NotContains(t, page, "mem=1g")
	assert.Contains(t, page, "- gostack `s3/objects/persist=on/payload=64KiB/c=1`: put p50 1000.00 ms against 2.00")

	assert.Contains(t, page, "| put | 16 | 1.00 | 4.00 | 2.00 | 8.00 | 50.0% | 50.0% |")
	assert.Contains(t, page, "| get | 64 | 0.10 | 0.40 | 0.10 | 0.40 | 0.0% | 0.0% |")
}

func Test_page_p99_reduction_has_its_own_cell_and_summary_median(t *testing.T) {
	rep := s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 1000, 2000)

	// gostack's put p99 is slower than LocalStack's (24000 against 8000 us,
	// -200.0%) at c=1, and the get p99 is missing on LocalStack at c=64.
	for i, c := range rep.Targets[0].Cells {
		if c.Spec.Concurrency == levelLow {
			op := c.Ops[opPutObject]
			op.P99us = around(24000)
			rep.Targets[0].Cells[i].Ops[opPutObject] = op
		}
	}

	for i, c := range rep.Targets[1].Cells {
		if c.Spec.Concurrency == levelHigh {
			op := c.Ops[opGetObject]
			op.P99us = spread{}
			rep.Targets[1].Cells[i].Ops[opGetObject] = op
		}
	}

	dir := t.TempDir()
	writeResult(t, dir, rep)

	page := renderResults(t, dir)

	// Per-cell: slower p99 is negative, a missing p99 is the no-value mark.
	assert.Contains(t, page, "| put | 1 | 1.00 | 24.00 | 2.00 | 8.00 | 50.0% | -200.0% |")
	assert.Contains(t, page, "| get | 64 | 0.10 | 0.40 | 0.10 | 0.00 | 0.0% | n/a |")

	// Summary: five p99 ratios (0.5, 0.5, 1, 1, 3) with the median 1, so 0.0%;
	// the p50 median stays 25.0% over its six, and each Best and Worst comes from
	// its own percentile.
	assert.Contains(t, page, "| s3 | 2026-11-18 | 25.0% (6) | 50.0% `s3/objects/persist=off/payload=64KiB/c=1` put | "+
		"0.0% `s3/objects/persist=off/payload=64KiB/c=64` get | 0.0% (5) | "+
		"50.0% `s3/objects/persist=off/payload=64KiB/c=16` put | -200.0% `s3/objects/persist=off/payload=64KiB/c=1` put | ")
	assert.Contains(t, page, "| p50 reduction, median (comparisons) | Best (p50) | Worst (p50) | "+
		"p99 reduction, median (comparisons) | Best (p99) | Worst (p99) |")
	assert.Contains(t, page, "| p50 reduction | p99 reduction |\n")
}

func Test_page_without_localstack_shows_gostack_alone(t *testing.T) {
	dir := t.TempDir()
	rep := s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 1000, 2000)
	rep.Targets = rep.Targets[:1]
	writeResult(t, dir, rep)

	page := renderResults(t, dir)

	assert.Contains(t, page, "| s3 | 2026-11-18 | n/a | n/a | n/a | n/a | n/a | n/a | 50.0 MiB / n/a |")
	assert.Contains(t, page, "| put | 16 | 1.00 | 4.00 | n/a | n/a | n/a | n/a |\n")
	assert.NotContains(t, page, "| s3 | localstack |", "a target with no agentic result has no row")
}

func Test_page_reads_schema_2_and_schema_3_results(t *testing.T) {
	results, skipped, err := loadResults("results")
	require.NoError(t, err)

	byName := map[string]int{}
	for _, r := range results {
		byName[r.name] = r.rep.Schema
	}

	// Schema 2 is converted to 3 on load, with no ops/s; schema 3 carries it.
	// Later committed results join these, so the two are checked by name.
	assert.Equal(t, reportSchema, byName["2026-11-18-3971cef"])
	assert.Equal(t, reportSchema, byName["2026-11-18-7a928cc"])
	assert.Equal(t, []unusedResult{{"2026-11-18-bc1968c", "schema 1 holds no cells"}}, skipped)

	cells := map[string]cellResult{}

	for _, r := range results {
		gostack, ok := r.rep.target(targetGostack)
		require.True(t, ok)

		cells[r.name] = gostack.Cells[0]
	}

	assert.Zero(t, cells["2026-11-18-7a928cc"].OpsPerSec.Median, "schema 2 has no ops/s")
	assert.NotZero(t, cells["2026-11-18-3971cef"].OpsPerSec.Median, "schema 3 has ops/s")

	page := selectResults(results, skipped, codeServices()).markdown("../bench/results")

	assert.NotContains(t, page, "| sqs | not measured yet |")
	assert.NotContains(t, page, "| s3 | not measured yet |")
	assert.Contains(t, page, "- `2026-11-18-bc1968c`: schema 1 holds no cells")
	assert.Contains(t, page, "`2026-11-18-7a928cc`", "the schema 2 result is drawn on or named as left out")
}

func Test_page_takes_the_newest_result_of_a_service(t *testing.T) {
	older := s3PageReport("2026-11-17", "23:00:00Z", "bbb2222", 1000, 2000)
	sameDayLater := s3PageReport("2026-11-18", "09:00:00Z", "ccc3333", 1000, 4000)
	newest := s3PageReport("2026-11-18", "11:00:00Z", "aaa1111", 1000, 10_000)

	// The ratio of put is 0.5, 0.25 and 0.1 respectively, and get is 1.0.
	wantReduction := map[string]string{
		nameOlder:   "25.0% (6)",
		nameSameDay: "37.5% (6)",
		nameNewest:  "45.0% (6)",
	}

	tests := []struct {
		name string
		give []report
		want string
	}{
		{"the older and the newer", []report{older, sameDayLater}, nameSameDay},
		{"the same day, by the time of day", []report{newest, sameDayLater}, nameNewest},
		{"three, in any order", []report{sameDayLater, newest, older}, nameNewest},
		{"one", []report{older}, nameOlder},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, rep := range tt.give {
				writeResult(t, dir, rep)
			}

			page := renderResults(t, dir)

			assert.Contains(t, page, "| s3 | "+tt.want[:10]+" | "+wantReduction[tt.want]+" |")
			assert.Contains(t, page, "Result [`"+tt.want+"`]")

			for _, rep := range tt.give {
				name := rep.Date + "-" + rep.Commit
				if name == tt.want {
					continue
				}

				assert.Contains(t, page, "- `"+name+"`: a newer result holds every service it measured")
				assert.NotContains(t, page, "Result [`"+name+"`]")
			}
		})
	}
}

func Test_page_takes_each_service_from_its_own_newest_result(t *testing.T) {
	dir := t.TempDir()

	// The newest result covers sqs only, so s3 stays with the older one.
	writeResult(t, dir, s3PageReport("2026-11-17", "10:00:00Z", "bbb2222", 1000, 2000))

	sqsOnly := s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 1000, 2000)
	for i := range sqsOnly.Targets {
		for c := range sqsOnly.Targets[i].Cells {
			spec := sqsCellSpec(payloadSmall, queueStandard, shapeSingle, protoJSON, "", levelLow+c)
			sqsOnly.Targets[i].Cells[c] = s3Cell(spec, 1000, 100, 40*bytesPerMiB, 50*bytesPerMiB)
		}
	}

	writeResult(t, dir, sqsOnly)

	page := renderResults(t, dir)

	assert.Contains(t, page, "Result [`"+nameOlder+"`]", "s3")
	assert.Contains(t, page, "Result [`"+nameNewest+"`]", "sqs")
	assert.NotContains(t, page, "Not drawn on")
}

func Test_page_names_the_flags_of_its_service_only(t *testing.T) {
	dir := t.TempDir()
	// gostack is 30 times slower on put: a flag for s3, none for the others.
	writeResult(t, dir, s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 60_000, 2_000))

	page := renderResults(t, dir)

	assert.Contains(t, page, "### Flags: s3")
	assert.Contains(t, page, "- gostack `s3/objects/persist=off/payload=64KiB/c=1`: put p50 60.00 ms against 2.00")
	assert.NotContains(t, page, "### Flags: sqs")
}

func Test_page_folds_a_long_list_of_flags_and_counts_them(t *testing.T) {
	many := make([]string, collapseFlagsAbove+1)
	for i := range many {
		many[i] = "- a flag"
	}

	var b, short strings.Builder

	flagList(&b, "Title", many, "none")
	flagList(&short, "Title", many[:collapseFlagsAbove], "none")

	assert.Contains(t, b.String(), "<summary>11 flags</summary>")
	assert.Equal(t, 11, strings.Count(b.String(), "- a flag"), "a folded flag is still in the page")
	assert.NotContains(t, short.String(), "<details>")
	assert.Contains(t, short.String(), "- a flag")
}

func Test_page_is_the_same_bytes_for_the_same_results(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	reports := []report{
		s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 1000, 2000),
		s3PageReport("2026-11-17", "10:00:00Z", "bbb2222", 1000, 3000),
		s3PageReport("2026-11-19", "10:00:00Z", "ccc3333", 1000, 5000),
	}

	// Written in opposite orders: the order of the files on disk is not an input.
	for _, rep := range reports {
		writeResult(t, a, rep)
	}

	for _, rep := range slices.Backward(reports) {
		writeResult(t, b, rep)
	}

	first := renderResults(t, a)

	assert.Equal(t, first, renderResults(t, a), "twice over the same files")
	assert.Equal(t, first, renderResults(t, b), "the files in another order")

	committed := renderResults(t, "results")
	assert.Equal(t, committed, renderResults(t, "results"))
}

func Test_pageMain_writes_the_page_and_checks_it(t *testing.T) {
	results := t.TempDir()
	out := filepath.Join(t.TempDir(), "benchmarks.md")

	writeResult(t, results, s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 1000, 2000))

	var stdout bytes.Buffer

	args := []string{"-results", results, "-out", out}

	require.ErrorIs(t, pageMain(append(args, "-check"), &stdout), os.ErrNotExist, "no page to check yet")
	require.NoFileExists(t, out, "-check writes nothing")

	require.NoError(t, pageMain(args, &stdout))
	assert.Contains(t, stdout.String(), "wrote "+out+" from 1 result(s)")

	written, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(written), "# Benchmarks: gostack against LocalStack\n\n"+
		"Generated by `go run ./bench page`. Do not edit.\n"))
	link, err := filepath.Rel(filepath.Dir(out), results)
	require.NoError(t, err)
	assert.Contains(t, string(written), "]("+filepath.ToSlash(link)+"/"+nameNewest+".md)",
		"links to the full reports are relative to the page")

	stdout.Reset()
	require.NoError(t, pageMain(append(args, "-check"), &stdout))
	assert.Contains(t, stdout.String(), out+" is current")

	// A hand edit fails the check, and the check leaves the edit alone.
	require.NoError(t, os.WriteFile(out, append(written, []byte("a hand edit\n")...), fileMode))
	require.ErrorIs(t, pageMain(append(args, "-check"), &stdout), errPage)

	edited, err := os.ReadFile(out)
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(string(edited), "a hand edit\n"))

	// Writing again puts the generated page back.
	require.NoError(t, pageMain(args, &stdout))
	require.NoError(t, pageMain(append(args, "-check"), &stdout))
}

func Test_dispatch_runs_page(t *testing.T) {
	results := t.TempDir()
	writeResult(t, results, s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 1000, 2000))

	out := filepath.Join(t.TempDir(), "benchmarks.md")

	var stdout bytes.Buffer

	args := []string{"page", "-results", results, "-out", out}

	err := dispatch(t.Context(), args, strings.NewReader(""), &stdout, &stdout)
	require.NoError(t, err)
	assert.FileExists(t, out)
}

func Test_resultSchema_reads_the_schema_of_each_committed_result(t *testing.T) {
	for _, path := range []string{committedV1, committedV2, committedV3} {
		schema, err := resultSchema(path)
		require.NoError(t, err)
		assert.Equal(t, map[string]int{committedV1: 1, committedV2: 2, committedV3: 3}[path], schema, path)
	}
}

func Test_reductionText_is_the_percentage_gostack_is_faster(t *testing.T) {
	tests := []struct {
		name  string
		ratio float64
		want  string
	}{
		{"faster", 0.012, "98.8%"},
		{"half", 0.559, "44.1%"},
		{"slower is negative", 3.226, "-222.6%"},
		{"ten times slower", 10, "-900.0%"},
		{"equal", 1.0, zeroReduction},
		{"rounds to equal, never negative zero", 1.0004, zeroReduction},
		{"rounds to a hundred, never zero latency", 0.0004, ">99.9%"},
		{"just under the rounding edge", 0.0006, "99.9%"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, reductionText(tt.ratio))
		})
	}
}

func Test_method_reads_the_c1_limits_the_result_recorded(t *testing.T) {
	current := report{Settings: settings{CellSeconds: 2, C1MinOps: 500, C1MaxSeconds: 9}}
	assert.Equal(t, "first cycle untimed; c=1 to 500 timings or 9 s, the rest 2 s", current.method(),
		"the limits come from the result, not from the bench that renders it")
	assert.Contains(t, current.markdown(), "(first cycle untimed; c=1 to 500 timings or 9 s, the rest 2 s)")

	old := report{Settings: settings{CellSeconds: 2}}
	assert.Equal(t, "first cycle timed; every cell 2 s; no timing counts, so every p99 is a run's maximum",
		old.method())

	current.Settings.PersistFrequency = 1
	assert.Equal(t, "first cycle untimed; c=1 with persistence off to 500 timings or 9 s, the rest 2 s; "+
		"persistence on saves every 1 s", current.method())
}
