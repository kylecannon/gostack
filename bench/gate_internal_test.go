package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withHeadline makes set the headline list for the test.
func withHeadline(t *testing.T, set headlineSet) {
	t.Helper()

	was := headline
	headline = set

	t.Cleanup(func() { headline = was })
}

const (
	tierPkg  = "example.com/x"
	tierHead = "Head"
	tierRest = "Rest"

	pct12 = "+12.00%"
	pct30 = "+30.00%"
)

// tierHeadline is a list of one headline cell, tierHead.
func tierHeadline(t *testing.T) {
	t.Helper()

	withHeadline(t, headlineSet{Benchstat: []headlineBench{{Package: tierPkg, Benchmark: tierHead}}})
}

// statTable is a table of benchstat's output for one unit, with a row for each
// name and change.
func statTable(unit string, rows ...[2]string) string {
	var b strings.Builder

	b.WriteString("        │   old.txt   │      new.txt       │\n")
	fmt.Fprintf(&b, "        │   %s   │   %s   vs base │\n", unit, unit)

	for _, r := range rows {
		if strings.HasPrefix(r[1], "~") {
			fmt.Fprintf(&b, "%-30s 100.0 ± 1%%   101.0 ± 1%%        ~ (p=0.400 n=10)\n", r[0])

			continue
		}

		fmt.Fprintf(&b, "%-30s 100.0 ± 1%%   112.0 ± 1%%  %s (p=0.000 n=10)\n", r[0], r[1])
	}

	return b.String() + "\n"
}

// statText is benchstat's output for tierPkg: one table for each unit.
func statText(tables ...string) string {
	return "goos: linux\ngoarch: amd64\npkg: " + tierPkg + "\ncpu: Fake CPU\n" + strings.Join(tables, "")
}

// gateRun runs the gate on text, with the rerun's output when rerun is not "",
// and returns what it wrote and the plan of the benchmarks to rerun.
func gateRun(t *testing.T, text, rerun string) (out, plan string, err error) {
	t.Helper()

	dir := t.TempDir()
	planPath := filepath.Join(dir, "rerun.plan")
	args := []string{"-rerun-plan", planPath}

	if rerun != "" {
		rerunPath := filepath.Join(dir, "rerun.txt")
		require.NoError(t, os.WriteFile(rerunPath, []byte(rerun), 0o600))

		args = append(args, "-rerun", rerunPath)
	}

	var buf bytes.Buffer

	err = gateMain(t.Context(), args, strings.NewReader(text), &buf, nil)

	written, readErr := os.ReadFile(planPath)
	require.NoError(t, readErr, "the gate always writes the plan it was asked for")

	return buf.String(), string(written), err
}

// A headline cell fails at +12%, the same change passes on the rest of the
// matrix, and the rest fails at +30%.
func Test_gate_tiers_time_by_cell(t *testing.T) {
	tierHeadline(t)

	tests := []struct {
		name    string
		give    string
		wantRow string
		wantErr bool
	}{
		{
			name: "a headline cell at +12% fails", give: tierHead + "-4", wantRow: tierHead + "-4 sec/op +12.00% (p=0.000)",
			wantErr: true,
		},
		{name: "a matrix cell at +12% passes", give: tierRest + "-4"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text := statText(statTable("sec/op", [2]string{tt.give, pct12}))

			out, _, err := gateRun(t, text, "")
			if !tt.wantErr {
				require.NoError(t, err)
				assert.Contains(t, out, "no benchmark regressed")

				return
			}

			require.ErrorIs(t, err, errRegression)
			assert.Contains(t, out, tt.wantRow)
			assert.Contains(t, out, "past the 10% limit of a headline cell")
		})
	}

	t.Run("a matrix cell at +30% fails", func(t *testing.T) {
		text := statText(statTable("sec/op", [2]string{tierRest + "-4", pct30}))

		out, _, err := gateRun(t, text, "")
		require.ErrorIs(t, err, errRegression)
		assert.Contains(t, out, tierRest+"-4 sec/op +30.00% (p=0.000), past the 25% limit of a matrix cell")
	})

	t.Run("a throughput on a matrix cell falls past 25% to fail", func(t *testing.T) {
		pass := statText(statTable("B/s", [2]string{tierRest + "-4", "-12.00%"}))
		_, _, err := gateRun(t, pass, "")
		require.NoError(t, err)

		fail := statText(statTable("B/s", [2]string{tierRest + "-4", "-30.00%"}))
		_, _, err = gateRun(t, fail, "")
		require.ErrorIs(t, err, errRegression)
	})
}

// Memory is strict on every cell: a matrix cell keeps today's 10% rule for B/op
// and allocs/op.
func Test_gate_memory_is_strict_on_every_cell(t *testing.T) {
	tierHeadline(t)

	// One allocation more on a benchmark of nine is +11.11%.
	allocs := statText(statTable("allocs/op", [2]string{tierRest + "-4", "+11.11%"}))

	out, _, err := gateRun(t, allocs, "")
	require.ErrorIs(t, err, errRegression, "allocs +1 on a matrix cell fails")
	assert.Contains(t, out, tierRest+"-4 allocs/op +11.11% (p=0.000), past the 10% limit of a memory")

	bytesPerOp := statText(statTable("B/op", [2]string{tierRest + "-4", "+10.50%"}))
	_, _, err = gateRun(t, bytesPerOp, "")
	require.ErrorIs(t, err, errRegression, "B/op +10.5% on a matrix cell fails")

	under := statText(statTable("allocs/op", [2]string{tierRest + "-4", "+9.00%"}))
	_, _, err = gateRun(t, under, "")
	require.NoError(t, err)
}

// A time row that fails is measured again before it fails the run: it passes
// when the rerun does not fail it, and fails when the rerun does.
func Test_gate_rerun_decides_a_failed_time_row(t *testing.T) {
	tierHeadline(t)

	first := statText(statTable("sec/op", [2]string{tierRest + "-4", pct30}))

	t.Run("a fail followed by a passing rerun passes", func(t *testing.T) {
		rerun := statText(statTable("sec/op", [2]string{tierRest + "-4", "~"}))

		out, plan, err := gateRun(t, first, rerun)
		require.NoError(t, err)
		assert.Equal(t, "example.com/x ^BenchmarkRest$\n", plan)
		assert.Contains(t, out, "First run, 1 past their limit", "both verdicts are printed")
		assert.Contains(t, out, "Rerun of the time benchmarks that failed")
		assert.Contains(t, out, "passed: "+tierRest+"-4 sec/op +30.00%")
		assert.Contains(t, out, "no benchmark regressed")
	})

	t.Run("a rerun under the limit passes", func(t *testing.T) {
		rerun := statText(statTable("sec/op", [2]string{tierRest + "-4", pct12}))

		_, _, err := gateRun(t, first, rerun)
		require.NoError(t, err, "+12% is under the 25% limit of a matrix cell")
	})

	t.Run("a fail followed by a failing rerun fails", func(t *testing.T) {
		rerun := statText(statTable("sec/op", [2]string{tierRest + "-4", "+28.00%"}))

		out, _, err := gateRun(t, first, rerun)
		require.ErrorIs(t, err, errRegression)
		assert.Contains(t, err.Error(), "1 over the limit")
		assert.Contains(t, out, "First run, 1 past their limit")
		assert.Contains(t, out, "failed again: "+tierRest+"-4 sec/op +28.00%")
		assert.Contains(t, out, "regressions past their limit after the rerun")
	})

	t.Run("a rerun that did not measure the row does not clear it", func(t *testing.T) {
		rerun := statText(statTable("sec/op", [2]string{"Other-4", "~"}))

		out, _, err := gateRun(t, first, rerun)
		require.ErrorIs(t, err, errRegression)
		assert.Contains(t, out, "not measured by the rerun: "+tierRest+"-4")
	})

	t.Run("a rerun measured on a runner of another CPU count clears the row", func(t *testing.T) {
		rerun := statText(statTable("sec/op", [2]string{tierRest + "-2", "~"}))

		_, _, err := gateRun(t, first, rerun)
		require.NoError(t, err)
	})

	t.Run("an empty rerun is an error", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "rerun.txt")
		require.NoError(t, os.WriteFile(path, []byte("\n"), 0o600))

		var out bytes.Buffer

		err := gateMain(t.Context(), []string{"-rerun", path}, strings.NewReader(first), &out, nil)
		require.ErrorIs(t, err, errEmptyRerun)
	})

	t.Run("a memory failure is never rerun", func(t *testing.T) {
		memory := statText(tierPkg,
			statTable("sec/op", [2]string{tierRest + "-4", pct30}),
			statTable("allocs/op", [2]string{tierRest + "-4", "+20.00%"}))
		rerun := statText(tierPkg,
			statTable("sec/op", [2]string{tierRest + "-4", "~"}),
			statTable("allocs/op", [2]string{tierRest + "-4", "~"}))

		out, plan, err := gateRun(t, memory, rerun)
		require.ErrorIs(t, err, errRegression)
		assert.Contains(t, err.Error(), "1 over the limit", "the time row cleared and the memory row stands")
		assert.Contains(t, out, "not rerun, memory is strict: "+tierRest+"-4 allocs/op +20.00%")
		assert.Equal(t, "example.com/x ^BenchmarkRest$\n", plan, "the plan holds the time row only")
	})

	t.Run("no failing time row leaves the plan empty", func(t *testing.T) {
		clean := statText(statTable("sec/op", [2]string{tierRest + "-4", pct12}))

		_, plan, err := gateRun(t, clean, "")
		require.NoError(t, err)
		assert.Empty(t, plan)
	})
}

// The plan names the benchmarks that failed, so that the rerun measures those
// and no others.
func Test_rerunPlan(t *testing.T) {
	rows := func(names ...string) []benchRow {
		out := make([]benchRow, 0, len(names))

		for _, name := range names {
			pkg, bench, _ := strings.Cut(name, " ")
			out = append(out, benchRow{pkg: pkg, name: bench, unit: "sec/op"})
		}

		return out
	}

	tests := []struct {
		name string
		give []benchRow
		want string
	}{
		{name: "a benchmark without sub-benchmarks", give: rows("p/a Fast-4"), want: "p/a ^BenchmarkFast$\n"},
		{
			name: "a cell is anchored at every level and the CPU suffix is left out",
			give: rows("p/a Send/proto=json/payload=1KiB-8"),
			want: "p/a ^BenchmarkSend$/^proto=json$/^payload=1KiB$\n",
		},
		{
			name: "regex characters of a name are quoted",
			give: rows("p/a Parse/v1.2(x)-8"), want: "p/a ^BenchmarkParse$/^v1\\.2\\(x\\)$\n",
		},
		{
			name: "cells of one package meet in one line, alternatives per level",
			give: rows("p/a Send/c=1-8", "p/a Get/c=16-8", "p/a Send/c=16-8"),
			want: "p/a ^(?:BenchmarkGet|BenchmarkSend)$/^(?:c=1|c=16)$\n",
		},
		{
			name: "a line for each package, in order",
			give: rows("p/b Y/x-8", "p/a X/x-8"),
			want: "p/a ^BenchmarkX$/^x$\np/b ^BenchmarkY$/^x$\n",
		},
		{name: "no row, no plan", give: nil, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, rerunPlan(tt.give))
		})
	}
}

// An accepted entry for a time cell whose bound is under the cell's limit holds
// nothing, and the output says so.
func Test_unused_entry_bound_reads_the_tier(t *testing.T) {
	tierHeadline(t)

	entries, err := parseAccepted([]byte(
		benchstatEntry(tierPkg, tierRest, "sec/op", "+20%")+"\n"+
			benchstatEntry(tierPkg, tierHead, "sec/op", "+20%")+"\n"+
			benchstatEntry(tierPkg, tierRest, "allocs/op", "+5%")), "test")
	require.NoError(t, err)

	unused := acceptedSet{entries: entries}.unused(gateBenchstat, nil)
	require.Len(t, unused, 3)

	assert.Contains(t, unused[0], "at or under what the gate flags (a rise past 25%)", "20% is under a matrix cell's 25%")
	assert.NotContains(t, unused[1], "at or under", "20% holds a headline cell's 12%")
	assert.Contains(t, unused[2], "at or under what the gate flags (a rise past 10%)", "memory flags at 10%")
}

// bench/headline.yaml is built into the binary and every name in it is real.
func Test_headline_list_names_real_cells(t *testing.T) {
	require.NotEmpty(t, headline.Benchstat)
	require.NotEmpty(t, headline.System)

	for _, b := range headline.Benchstat {
		top, _, _ := strings.Cut(b.Benchmark, "/")
		dir := filepath.Join("..", filepath.FromSlash(b.Package))

		files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
		require.NoError(t, err)
		require.NotEmpty(t, files, "package %s holds no test file", b.Package)

		found := false

		for _, f := range files {
			text, err := os.ReadFile(f)
			require.NoError(t, err)

			if strings.Contains(string(text), "func Benchmark"+top+"(") {
				found = true

				break
			}
		}

		assert.True(t, found, "%s holds no func Benchmark%s", b.Package, top)
	}

	ids := map[string]bool{}

	for _, profile := range []string{profileQuick, profileFull} {
		for _, c := range cellsFor(profile, target{name: targetGostack, persistable: true}) {
			ids[c.id()] = true
		}
	}

	for _, cell := range headline.System {
		assert.True(t, ids[cell], "no cell of the quick or full profile is named %s", cell)
	}
}

func Test_parseHeadline(t *testing.T) {
	tests := []struct {
		name string
		give string
		want string
	}{
		{name: "empty is a list of none", give: "{}\n"},
		{name: "a benchmark", give: "benchstat:\n  - package: p\n    benchmark: A/b\n"},
		{
			name: "a Benchmark prefix", give: "benchstat:\n  - package: p\n    benchmark: BenchmarkA\n",
			want: "not a row name as benchstat prints it",
		},
		{
			name: "a -GOMAXPROCS suffix", give: "benchstat:\n  - package: p\n    benchmark: A/b-8\n",
			want: "leave the -GOMAXPROCS suffix out",
		},
		{
			name: "a missing package", give: "benchstat:\n  - benchmark: A\n", want: "needs a package and a benchmark",
		},
		{
			name: "a repeat",
			give: "benchstat:\n  - package: p\n    benchmark: A\n  - package: p\n    benchmark: A\n",
			want: "listed twice",
		},
		{name: "a system cell with a space", give: "system:\n  - \"a b\"\n", want: "is not a cell id"},
		{name: "a system repeat", give: "system:\n  - a/b\n  - a/b\n", want: "listed twice"},
		{name: "an unknown field", give: "benchmarks: []\n", want: "headline list"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseHeadline([]byte(tt.give), "test")
			if tt.want == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, errHeadline)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

// A headline entry names a cell exactly, apart from the -GOMAXPROCS suffix: it
// does not take a cell below it, or one that only shares its start.
func Test_headline_matches_a_cell_exactly(t *testing.T) {
	set := headlineSet{Benchstat: []headlineBench{{Package: "internal/service/sqs", Benchmark: "Send/c=1"}}}
	module := modulePath()

	assert.True(t, set.holdsBench(module+"/internal/service/sqs", "Send/c=1-8"))
	assert.True(t, set.holdsBench(module+"/internal/service/sqs", "Send/c=1"))
	assert.True(t, set.holdsBench("internal/service/sqs", "Send/c=1-2"))
	assert.False(t, set.holdsBench(module+"/internal/service/sqs", "Send/c=16-8"), "c=16 is another cell")
	assert.False(t, set.holdsBench(module+"/internal/service/sqs", "Send/c=1/attrs=10-8"), "a cell below it")
	assert.False(t, set.holdsBench(module+"/internal/service/sns", "Send/c=1-8"), "another package")
	assert.False(t, set.holdsBench("other.example/"+module+"/internal/service/sqs", "Send/c=1-8"))
}
