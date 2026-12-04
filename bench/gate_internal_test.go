package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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

// withoutHeadlineGaps keeps of the headline list the entries that the rows of text
// leave nothing to check: the gate fails an entry of a package the input holds that
// no row of it matches, and a test that feeds a few rows of a real package would
// trip that check. The tier of every row of text is unchanged.
func withoutHeadlineGaps(t *testing.T, text string) {
	t.Helper()

	scan, err := scanBenchstat(strings.NewReader(text))
	require.NoError(t, err)

	j := judgement{packages: scan.packages, names: scan.names}
	set := headlineSet{System: headline.System}

	for _, b := range headline.Benchstat {
		if j.headlineGaps(headlineSet{Benchstat: []headlineBench{b}}) == nil {
			set.Benchstat = append(set.Benchstat, b)
		}
	}

	withHeadline(t, set)
}

const (
	tierPkg  = "example.com/x"
	tierHead = "Head"
	tierRest = "Rest"
	otherRow = "Other-4"

	pct12 = "+12.00%"
	pct30 = "+30.00%"
)

// tierHeadline is a list of one headline cell, tierHead.
func tierHeadline(t *testing.T) {
	t.Helper()

	withHeadline(t, headlineSet{Benchstat: []headlineBench{{Package: tierPkg, Benchmark: tierHead}}})
}

// statTable is a table of benchstat's output for one unit, with a row for each
// name and change, and an unchanged row of the headline cell tierHead unless the
// rows have one: the gate fails a headline entry that no row of its package names.
func statTable(unit string, rows ...[2]string) string {
	var b strings.Builder

	b.WriteString("        │   old.txt   │      new.txt       │\n")
	fmt.Fprintf(&b, "        │   %s   │   %s   vs base │\n", unit, unit)

	if !slices.ContainsFunc(rows, func(r [2]string) bool { return strings.HasPrefix(r[0], tierHead) }) {
		rows = append([][2]string{{tierHead + "-4", "~"}}, rows...)
	}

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
	assert.Contains(t, out, tierRest+"-4 allocs/op +11.11% (p=0.000), past the 10% limit of a strict unit")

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
		assert.Equal(t, "example.com/x ^(BenchmarkRest)$\n", plan)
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
		rerun := statText(statTable("sec/op", [2]string{otherRow, "~"}))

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
		memory := statText(
			statTable("sec/op", [2]string{tierRest + "-4", pct30}),
			statTable("allocs/op", [2]string{tierRest + "-4", "+20.00%"}))
		rerun := statText(
			statTable("sec/op", [2]string{tierRest + "-4", "~"}),
			statTable("allocs/op", [2]string{tierRest + "-4", "~"}))

		out, plan, err := gateRun(t, memory, rerun)
		require.ErrorIs(t, err, errRegression)
		assert.Contains(t, err.Error(), "1 over the limit", "the time row cleared and the memory row stands")
		assert.Contains(t, out, "not rerun, this unit is strict: "+tierRest+"-4 allocs/op +20.00%")
		assert.Equal(t, "example.com/x ^(BenchmarkRest)$\n", plan, "the plan holds the time row only")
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
			out = append(out, benchRow{pkg: pkg, name: bench, unit: unitSecOp})
		}

		return out
	}

	tests := []struct {
		name string
		give []benchRow
		want string
	}{
		{name: "a benchmark without sub-benchmarks", give: rows("p/a Fast-4"), want: "p/a ^(BenchmarkFast)$\n"},
		{
			name: "a cell is anchored at every level and the CPU suffix is left out",
			give: rows("p/a Send/proto=json/payload=1KiB-8"),
			want: "p/a ^(BenchmarkSend)$/^(proto=json)$/^(payload=1KiB)$\n",
		},
		{
			name: "regex characters of a name are quoted",
			give: rows("p/a Parse/v1.2(x)-8"), want: "p/a ^(BenchmarkParse)$/^(v1\\.2\\(x\\))$\n",
		},
		{
			name: "cells of one package meet in one line, one path each",
			give: rows("p/a Send/c=1-8", "p/a Get/c=16-8", "p/a Send/c=16-8"),
			want: "p/a ^(BenchmarkGet)$/^(c=16)$|^(BenchmarkSend)$/^(c=1)$|^(BenchmarkSend)$/^(c=16)$\n",
		},
		{
			name: "rows of unequal depth in one package keep a path each",
			give: rows(
				"p/a SendMessage/proto=json/queue=standard/payload=256B-8",
				"p/a ReceiveMessage/proto=json/queue=standard/max=1/payload=256B-8"),
			want: "p/a ^(BenchmarkReceiveMessage)$/^(proto=json)$/^(queue=standard)$/^(max=1)$/^(payload=256B)$|" +
				"^(BenchmarkSendMessage)$/^(proto=json)$/^(queue=standard)$/^(payload=256B)$\n",
		},
		{
			name: "a row twice is one path",
			give: rows("p/a Fast-4", "p/a Fast-4"), want: "p/a ^(BenchmarkFast)$\n",
		},
		{
			name: "a line for each package, in order",
			give: rows("p/b Y/x-8", "p/a X/x-8"),
			want: "p/a ^(BenchmarkX)$/^(x)$\np/b ^(BenchmarkY)$/^(x)$\n",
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

// A throughput is flagged past a fall that reads as a larger rise in cost: 10% is
// +11.11% on a headline cell, and 25% is +33.33% on the rest of the matrix.
func Test_dead_bound_of_a_throughput_reads_the_tier(t *testing.T) {
	tierHeadline(t)

	entries, err := parseAccepted([]byte(
		benchstatEntry(tierPkg, tierHead, "B/s", "+11.11%")+"\n"+
			benchstatEntry(tierPkg, tierRest, "B/s", "+33.33%")+"\n"+
			benchstatEntry(tierPkg, "Other", "B/s", "+33.4%")), "test")
	require.NoError(t, err)

	unused := acceptedSet{entries: entries}.unused(gateBenchstat, nil)
	require.Len(t, unused, 3, "none matched a row, so all are listed")

	assert.Contains(t, unused[0], "a fall past 10%, which reads as a rise past +11.11%")
	assert.Contains(t, unused[1], "a fall past 25%, which reads as a rise past +33.33%")
	assert.NotContains(t, unused[2], "at or under", "+33.4% holds a fall of 25.1% on a matrix cell")
}

// bench/headline.yaml is built into the binary. This test checks that the
// top-level benchmark of each micro entry exists and that each system cell is a
// cell of the quick profile, which is what a pull request runs. It cannot check a
// sub-benchmark name: that takes a run, so `bench gate` fails an entry that no row
// of its package matches (Test_gate_fails_a_headline_entry_that_names_no_row).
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

	for _, c := range cellsFor(profileQuick, target{name: targetGostack, persistable: true}) {
		ids[c.id()] = true
	}

	services := map[string]bool{}

	for _, cell := range headline.System {
		assert.True(t, ids[cell], "no cell of the quick profile is named %s", cell)

		service, _, _ := strings.Cut(cell, "/")
		services[service] = true
	}

	// Every service of the system bench that has a headline micro benchmark has a
	// system headline cell a pull request runs.
	for _, service := range []string{serviceSQS, "s3", "dynamodb", "kms", "sns", "secretsmanager", "ssm", serviceSES} {
		assert.True(t, services[service], "no headline system cell of %s is in the quick profile", service)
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

// goBench runs `go test -bench` with bench in the module of dir for one iteration
// of each benchmark it matches, and returns what it printed.
func goBench(t *testing.T, dir, bench string) string {
	t.Helper()

	cmd := exec.CommandContext(t.Context(), "go", "test", "-vet=off", "-run", "^$", "-bench", bench,
		"-benchtime=1x", "-count=1", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=", "GOTOOLCHAIN=local", "GOWORK=off")

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))

	return string(out)
}

// unevenBenchmarks is a package whose benchmarks sit at different depths, the
// shape of the SQS matrix: SendMessage has three levels below it, ReceiveMessage
// four.
const unevenBenchmarks = `package fixture

import "testing"

func run(b *testing.B) {
	for range b.N {
	}
}

func BenchmarkSendMessage(b *testing.B) {
	b.Run("proto=json", func(b *testing.B) {
		b.Run("queue=standard", func(b *testing.B) {
			b.Run("payload=256B", run)
			b.Run("payload=1KiB", run)
		})
	})
}

func BenchmarkReceiveMessage(b *testing.B) {
	b.Run("proto=json", func(b *testing.B) {
		b.Run("queue=standard", func(b *testing.B) {
			b.Run("max=1", func(b *testing.B) {
				b.Run("payload=256B", run)
			})
		})
	})
}

func BenchmarkOther(b *testing.B) {
	b.Run("a=1", run)
}
`

// The rerun measures every failing row, whatever its depth: a plan with one
// expression per level, as deep as the deepest row, would run the shallower row
// once to find its sub-benchmarks, and print nothing for it.
func Test_rerunPlan_measures_rows_of_unequal_depth(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module fixture\n\ngo 1.24\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "x_test.go"), []byte(unevenBenchmarks), 0o600))

	send := "SendMessage/proto=json/queue=standard/payload=256B"
	receive := "ReceiveMessage/proto=json/queue=standard/max=1/payload=256B"
	rows := []benchRow{
		{pkg: "fixture", name: send + "-8", unit: "sec/op"},
		{pkg: "fixture", name: receive + "-8", unit: "sec/op"},
	}

	measured := func(out, name string) bool {
		return regexp.MustCompile(`(?m)^Benchmark` + regexp.QuoteMeta(name) + `(-\d+)?\s+1\s`).MatchString(out)
	}

	t.Run("the plan measures both rows and no other", func(t *testing.T) {
		pkg, bench, ok := strings.Cut(strings.TrimSpace(rerunPlan(rows)), " ")
		require.True(t, ok)
		require.Equal(t, "fixture", pkg)

		out := goBench(t, dir, bench)

		assert.True(t, measured(out, send), "the shallower row is measured:\n%s", out)
		assert.True(t, measured(out, receive), "the deeper row is measured:\n%s", out)
		assert.NotContains(t, out, "payload=1KiB", "a sibling of a row is not")
		assert.NotContains(t, out, "BenchmarkOther")
	})

	t.Run("one expression per level misses the shallower row", func(t *testing.T) {
		const perLevel = "^(?:BenchmarkReceiveMessage|BenchmarkSendMessage)$/^proto=json$/^queue=standard$/" +
			"^(?:max=1|payload=256B)$/^payload=256B$"

		out := goBench(t, dir, perLevel)

		assert.True(t, measured(out, receive))
		assert.False(t, measured(out, send), "the shallower row prints nothing:\n%s", out)
	})
}

// A headline entry that no row of its package names gates nothing: a renamed axis
// leaves it matching nothing, and the gate fails it.
func Test_gate_fails_a_headline_entry_that_names_no_row(t *testing.T) {
	const entry = "Send/payload=4KiB"

	gate := func(t *testing.T, text string, list ...headlineBench) error {
		t.Helper()

		withHeadline(t, headlineSet{Benchstat: list})

		var out bytes.Buffer

		return gateMain(t.Context(), nil, strings.NewReader(text), &out, nil)
	}

	listed := headlineBench{Package: tierPkg, Benchmark: entry}
	absent := headlineBench{Package: "example.com/absent", Benchmark: "Whatever/x=1"}

	t.Run("a renamed axis", func(t *testing.T) {
		err := gate(t, statText(statTable("sec/op", [2]string{"Send/size=4KiB-4", "~"})), listed, absent)

		require.ErrorIs(t, err, errHeadlineGap)
		assert.Contains(t, err.Error(), "headline entry matches no row: "+tierPkg+" "+entry)
		assert.NotContains(t, err.Error(), "absent", "a package the input does not hold is not checked")
	})

	t.Run("a cell below the entry is not the entry", func(t *testing.T) {
		err := gate(t, statText(statTable("sec/op", [2]string{"Send/payload=4KiB/attrs=10-4", "~"})), listed)

		require.ErrorIs(t, err, errHeadlineGap)
	})

	t.Run("a row that matches, with or without a change", func(t *testing.T) {
		require.NoError(t, gate(t, statText(statTable("sec/op", [2]string{"Send/payload=4KiB-4", "~"})), listed))
		require.NoError(t, gate(t, statText(statTable("sec/op", [2]string{"Send/payload=4KiB-4", "+3.00%"})), listed))
	})

	t.Run("a row only the head holds counts", func(t *testing.T) {
		text := statText("        │   old.txt   │      new.txt       │\n" +
			"        │   sec/op   │   sec/op   vs base │\n" +
			"Send/payload=4KiB-4              ¹   101.0 ± 1%   ?   ²\n" +
			"¹ no baseline\n")

		require.NoError(t, gate(t, text, listed))
	})

	t.Run("a package the input does not hold is not checked", func(t *testing.T) {
		require.NoError(t, gate(t, statText(statTable("sec/op", [2]string{otherRow, "~"})), absent))
	})

	// bench select leaves out a top-level benchmark that only the head holds, so a
	// pull request that adds or renames one has no row of it in a package that is
	// compared. That is not a gap; a row of the top-level benchmark that is not the
	// entry is.
	t.Run("a top-level benchmark with no row at all was not planned", func(t *testing.T) {
		require.NoError(t, gate(t, statText(statTable("sec/op", [2]string{otherRow, "~"})), listed))
	})

	t.Run("the same top-level benchmark with rows, none of them the entry, is a gap", func(t *testing.T) {
		text := statText(statTable("sec/op", [2]string{otherRow, "~"}, [2]string{"Send/payload=1KiB-4", "~"}))
		err := gate(t, text, listed)

		require.ErrorIs(t, err, errHeadlineGap)
	})

	t.Run("a top-level benchmark that is the entry alone", func(t *testing.T) {
		alone := headlineBench{Package: tierPkg, Benchmark: "Send"}

		require.NoError(t, gate(t, statText(statTable("sec/op", [2]string{otherRow, "~"})), alone))
		require.NoError(t, gate(t, statText(statTable("sec/op", [2]string{"Send-4", "~"})), alone))
	})
}

// A headline gap fails the run and does not hide the regressions of the same
// run: they are printed first.
func Test_gate_prints_the_regressions_before_a_headline_gap(t *testing.T) {
	withHeadline(t, headlineSet{Benchstat: []headlineBench{
		{Package: tierPkg, Benchmark: tierHead},
		{Package: tierPkg, Benchmark: "Send/payload=4KiB"},
	}})

	text := statText(statTable("sec/op",
		[2]string{"Send/size=4KiB-4", "~"},
		[2]string{tierRest + "-4", pct30}))

	var out bytes.Buffer

	err := gateMain(t.Context(), nil, strings.NewReader(text), &out, nil)

	require.ErrorIs(t, err, errHeadlineGap)
	require.ErrorIs(t, err, errRegression)
	assert.Contains(t, out.String(), tierRest, "the regression is in the report")
	assert.Contains(t, out.String(), "regressions past their limit")
}

// A run with more failing time rows than a rerun takes is not noise: the plan is
// empty, the first run decides, and the output says why.
func Test_gate_does_not_rerun_a_wide_failure(t *testing.T) {
	tierHeadline(t)

	// failing is n benchmarks that fail on sec/op and, when throughput is set, on
	// B/s as well: a benchmark that calls SetBytes fails both units at once.
	failing := func(n int, throughput bool) (first, again string) {
		rows, fall, clean := make([][2]string, 0, n), make([][2]string, 0, n), make([][2]string, 0, n)

		for i := range n {
			name := fmt.Sprintf("Rest%02d-4", i)
			rows = append(rows, [2]string{name, pct30})
			fall = append(fall, [2]string{name, "-30.00%"})
			clean = append(clean, [2]string{name, "~"})
		}

		first = statText(statTable("sec/op", rows...))
		again = statText(statTable("sec/op", clean...))

		if throughput {
			first = statText(statTable("sec/op", rows...), statTable("B/s", fall...))
			again = statText(statTable("sec/op", clean...), statTable("B/s", clean...))
		}

		return first, again
	}

	t.Run("the most a rerun takes is rerun", func(t *testing.T) {
		first, again := failing(maxRerunBenchmarks, false)

		out, plan, err := gateRun(t, first, again)
		require.NoError(t, err)
		assert.NotEmpty(t, plan)
		assert.Contains(t, out, "Rerun of the time benchmarks that failed")
	})

	t.Run("one more is not", func(t *testing.T) {
		first, again := failing(maxRerunBenchmarks+1, false)

		out, plan, err := gateRun(t, first, again)
		require.ErrorIs(t, err, errRegression, "a rerun that would clear every row is not read")
		assert.Contains(t, err.Error(), fmt.Sprintf("%d over the limit", maxRerunBenchmarks+1))
		assert.Empty(t, plan)
		assert.Contains(t, out, "too many rows to be noise")
		assert.NotContains(t, out, "Rerun of the time benchmarks that failed")
	})

	// The cap counts benchmarks. A benchmark that fails sec/op and B/s together is
	// one: the most a rerun takes, at two rows each, is still rerun.
	t.Run("a benchmark failing two units counts once", func(t *testing.T) {
		first, again := failing(maxRerunBenchmarks, true)

		out, plan, err := gateRun(t, first, again)
		require.NoError(t, err)
		assert.NotEmpty(t, plan)
		assert.Contains(t, out, "Rerun of the time benchmarks that failed")
	})

	t.Run("one more benchmark failing two units is not rerun", func(t *testing.T) {
		first, again := failing(maxRerunBenchmarks+1, true)

		out, plan, err := gateRun(t, first, again)
		require.ErrorIs(t, err, errRegression)
		assert.Empty(t, plan)
		assert.Contains(t, out, fmt.Sprintf("%d benchmarks failed a time limit", maxRerunBenchmarks+1))
	})
}

// The matrix limit and the rerun are for the units that move with the runner.
// A unit the list does not name is strict and is never rerun.
func Test_gate_time_units_are_listed(t *testing.T) {
	tierHeadline(t)

	t.Run("a listed custom time unit gets the matrix limit", func(t *testing.T) {
		_, _, err := gateRun(t, statText(statTable("lock-ms", [2]string{tierRest + "-4", pct12})), "")
		require.NoError(t, err)

		_, plan, err := gateRun(t, statText(statTable("lock-ms", [2]string{tierRest + "-4", pct30})), "")
		require.ErrorIs(t, err, errRegression)
		assert.NotEmpty(t, plan, "and a rerun")
	})

	// The count of publishes slower than 10 ms moves with the runner's timing.
	t.Run("the count of slow publishes gets the matrix limit and a rerun", func(t *testing.T) {
		_, _, err := gateRun(t, statText(statTable("victim-over-10ms-n", [2]string{tierRest + "-4", pct12})), "")
		require.NoError(t, err)

		_, plan, err := gateRun(t, statText(statTable("victim-over-10ms-n", [2]string{tierRest + "-4", pct30})), "")
		require.ErrorIs(t, err, errRegression)
		assert.NotEmpty(t, plan)
	})

	t.Run("an unlisted unit is strict and not rerun", func(t *testing.T) {
		first := statText(statTable("widgets/op", [2]string{tierRest + "-4", pct12}))
		rerun := statText(statTable("widgets/op", [2]string{tierRest + "-4", "~"}))

		out, plan, err := gateRun(t, first, rerun)
		require.ErrorIs(t, err, errRegression)
		assert.Empty(t, plan)
		assert.Contains(t, out, "past the 10% limit of a strict unit")
	})
}

// A change cannot loosen its own gate: the gate applies the union of the base's
// headline list and its own.
func Test_gate_applies_the_base_headline_list(t *testing.T) {
	withHeadline(t, headlineSet{})

	basePath := filepath.Join(t.TempDir(), "headline.yaml")
	require.NoError(t, os.WriteFile(basePath,
		[]byte("benchstat:\n  - package: "+tierPkg+"\n    benchmark: "+tierHead+"\n"), 0o600))

	text := statText(statTable("sec/op", [2]string{tierHead + "-4", pct12}))

	gate := func(args ...string) error {
		var out bytes.Buffer

		return gateMain(t.Context(), args, strings.NewReader(text), &out, nil)
	}

	require.NoError(t, gate(), "the head's list holds no cell, so +12% is within the matrix limit")
	require.ErrorIs(t, gate("-base-headline", basePath), errRegression, "the base's list holds it")
	assert.False(t, headline.holdsBench(tierPkg, tierHead), "the list is put back")

	err := gate("-base-headline", filepath.Join(t.TempDir(), "absent.yaml"))
	require.ErrorContains(t, err, "read the base's headline list")
}
