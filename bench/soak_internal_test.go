package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errSegment = errors.New("segment failed")

func Test_runSegments_keeps_each_segment_with_its_end(t *testing.T) {
	began := time.Now().Add(-time.Minute)

	segs, err := runSegments(t.Context(), 3, began, func(_ context.Context, i int) (runResult, error) {
		return runResult{Cycles: i + 1}, nil
	})
	require.NoError(t, err)
	require.Len(t, segs, 3)

	for i, seg := range segs {
		assert.Equal(t, i+1, seg.Cycles)
		assert.GreaterOrEqual(t, seg.AtSeconds, 60.0, "the time runs from began")

		if i > 0 {
			assert.GreaterOrEqual(t, seg.AtSeconds, segs[i-1].AtSeconds)
		}
	}
}

// A failed segment ends the soak: the ones before it are kept, it is not, and
// the error names it.
func Test_runSegments_stops_at_the_first_failed_segment(t *testing.T) {
	ran := 0

	segs, err := runSegments(t.Context(), 5, time.Now(), func(_ context.Context, i int) (runResult, error) {
		ran++
		if i == 2 {
			return runResult{Cycles: 99}, errSegment
		}

		return runResult{Cycles: 1}, nil
	})
	require.ErrorIs(t, err, errSegment)
	require.ErrorContains(t, err, "segment 3 of 5")
	assert.Len(t, segs, 2)
	assert.Equal(t, 3, ran)
}

func soakOf(rss ...uint64) soakRun {
	run := soakRun{ID: mixedCell(levelMid).id(), Spec: mixedCell(levelMid), SegmentSeconds: 600, Planned: len(rss)}
	for i, r := range rss {
		run.Segments = append(run.Segments, soakSegment{
			AtSeconds: float64(i+1) * 600,
			Cycles:    100, CyclesPerSec: 50, Usage: usage{EndRSSBytes: r, PeakRSSBytes: r},
			Ops: map[string]opStats{opMixedS3Put: {Count: 100, P50us: 1000, P99us: 2000}},
		})
	}

	return run
}

// The growth leaves out the first segment, which holds the target warming up,
// and is the slope of the rest: 10 MiB every 10 minutes is 60 MiB an hour.
func Test_soakRun_rssGrowth(t *testing.T) {
	growing := soakOf(500*bytesPerMiB, 100*bytesPerMiB, 110*bytesPerMiB, 120*bytesPerMiB, 130*bytesPerMiB)

	g, ok := growing.rssGrowth()
	require.True(t, ok)
	assert.InDelta(t, 60*bytesPerMiB, g, 1)

	flat := soakOf(50*bytesPerMiB, 100*bytesPerMiB, 100*bytesPerMiB, 100*bytesPerMiB)

	g, ok = flat.rssGrowth()
	require.True(t, ok)
	assert.Zero(t, g)

	_, ok = soakOf(1, 2).rssGrowth()
	assert.False(t, ok, "one segment after the first is no slope")
}

func Test_noteSoak_names_each_segment_with_errors(t *testing.T) {
	run := soakOf(1, 2, 3)
	run.Segments[1].Ops = map[string]opStats{opMixedReceive: {Count: 8, Errors: 2}}

	var res targetResult

	res.noteSoak(run)

	assert.Equal(t, []string{"soak mixed/traffic/persist=off/c=16: segment 2: sqs-receive: 2 errors in 10 operations"},
		res.Problems)
}

func Test_parseOptions_soak_profile(t *testing.T) {
	opts, err := parseOptions([]string{"-profile=" + profileSoak, "-soak-segments=4", "-soak-segment=30s"})
	require.NoError(t, err)

	names := make([]string, len(opts.targets))
	for i, tg := range opts.targets {
		names[i] = tg.name
	}

	assert.Equal(t, []string{targetGostack, targetLocalstack}, names)

	s := opts.settings()
	assert.Equal(t, 4, s.SoakSegments)
	assert.InDelta(t, 30.0, s.SoakSegmentSeconds, 0)

	full, err := parseOptions([]string{"-profile=" + profileFull})
	require.NoError(t, err)
	assert.Zero(t, full.settings().SoakSegments, "a profile that does not soak records no soak")

	_, err = parseOptions([]string{"-profile=" + profileSoak, "-soak-segments=0"})
	require.Error(t, err)

	_, err = parseOptions([]string{"-profile=" + profileSoak, "-soak-segment=0s"})
	require.Error(t, err)

	p, _ := profileOf(profileSoak)
	assert.True(t, p.soak)
	assert.False(t, p.footprint)
	assert.False(t, p.agentic)
}

// soakReport is a soak profile result: the mixed cells and a soak of each target.
func soakReport(date, commit string) report {
	cell := func(p50 int64) cellResult {
		return cellResult{
			ID: mixedCell(levelMid).id(), Spec: mixedCell(levelMid), Runs: 3,
			Ops: map[string]opSpread{opMixedS3Put: {
				Count: 300, MinCount: 100, P50us: around(float64(p50)),
				P99us: around(float64(4 * p50)),
			}},
		}
	}

	return report{
		Schema: reportSchema, Date: date, Time: "10:00:00Z", Commit: commit, Profile: profileSoak,
		Host: hostInfo{Fingerprint: hostA},
		Targets: []targetResult{
			{Name: targetGostack, Cells: []cellResult{cell(500)}, Soaks: []soakRun{soakOf(
				40*bytesPerMiB, 30*bytesPerMiB, 30*bytesPerMiB, 30*bytesPerMiB)}},
			{Name: targetLocalstack, Cells: []cellResult{cell(2000)}, Soaks: []soakRun{soakOf(
				400*bytesPerMiB, 300*bytesPerMiB, 310*bytesPerMiB, 320*bytesPerMiB)}},
		},
	}
}

// The page draws its soak from the newest result that holds one, whichever is
// newer, and each service from the newest result that measured it: a full result
// after the soak takes the S3 rows and leaves the soak where it was.
func Test_page_shows_the_newest_soak_beside_the_newest_service_results(t *testing.T) {
	for _, tt := range []struct {
		name               string
		giveSoak, giveFull string
	}{
		{name: "soak newer", giveSoak: "2026-11-22", giveFull: "2026-11-21"},
		{name: "full newer", giveSoak: "2026-11-21", giveFull: "2026-11-22"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeResult(t, dir, soakReport(tt.giveSoak, "ddd4444"))
			writeResult(t, dir, s3PageReport(tt.giveFull, "10:00:00Z", "aaa1111", 1000, 2000))

			page := renderResults(t, dir)

			soakName := tt.giveSoak + "-ddd4444"
			assert.Contains(t, page, "## Soak\n\nResult [`"+soakName+"`](../bench/results/"+soakName+".md)")
			assert.Contains(t, page, "| gostack | 4 | 50.0 / 50.0 | 40.0 MiB / 30.0 MiB | 0.0 MiB/h |")
			assert.Contains(t, page, "| localstack | 4 | 50.0 / 50.0 | 400.0 MiB / 320.0 MiB | +60.0 MiB/h |")
			assert.Contains(t, page, "| s3-put | 1.00 / 2.00 | 1.00 / 2.00 | 1.00 / 2.00 | 1.00 / 2.00 |")
			assert.Contains(t, page, "| mixed | "+tt.giveSoak+" | 75.0% (1) |", "the mixed cells come from the soak result")
			assert.Contains(t, page, "| s3 | "+tt.giveFull+" |")
			assert.Contains(t, page, "| mixed, soak |", "the header names what the soak result is drawn on for")
			assert.Contains(t, page, "### mixed/traffic\n")
			assert.NotContains(t, page, "Not drawn on")
		})
	}

	empty := renderResults(t, t.TempDir())
	assert.Contains(t, empty, "## Soak\n\nNo committed result has a soak.")
	assert.Contains(t, empty, "| mixed | not measured yet |")

	_, persistTable, _ := strings.Cut(empty, "## Persistence on")
	assert.NotContains(t, persistTable, "| mixed |", "the mixed workload has no persistence-on cell")
	assert.Contains(t, persistTable, "| s3 | not measured yet |")
}

// The report of a soak run has the soak tables too.
func Test_report_markdown_has_the_soak(t *testing.T) {
	md := soakReport("2026-11-22", "ddd4444").markdown()

	assert.Contains(t, md, "## Soak\n\n`mixed/traffic/persist=off/c=16`, 4 segments of 10 min")
	assert.Contains(t, md, "<summary>Every segment</summary>")
	assert.Contains(t, md, "| localstack | 4 | 40 min | 50.0 | 320.0 MiB | 320.0 MiB | 0.0% | 0 |")
	assert.NotContains(t, s3PageReport("2026-11-21", "10:00:00Z", "aaa1111", 1000, 2000).markdown(), "## Soak")
}

// A growth that rounds to zero carries no sign, so a flat soak never reads as
// shrinking.
func Test_growthText(t *testing.T) {
	assert.Equal(t, "0.0 MiB/h", growthText(-0.04*bytesPerMiB))
	assert.Equal(t, "0.0 MiB/h", growthText(0.04*bytesPerMiB))
	assert.Equal(t, "-1.3 MiB/h", growthText(-1.26*bytesPerMiB))
	assert.Equal(t, "+60.0 MiB/h", growthText(60*bytesPerMiB))
}

// stoppedAfter is a soak of four segments that stopped after the first n.
func stoppedAfter(n int) soakRun {
	run := soakOf(40*bytesPerMiB, 30*bytesPerMiB, 30*bytesPerMiB, 30*bytesPerMiB)
	run.Segments = run.Segments[:n]
	run.Failed = "segment " + strconv.Itoa(n+1) + " of 4: the container exited"

	return run
}

// Each target's soak is shown with the segments it completed: the header gives
// the segments asked for, a soak that stopped says so, its last column is the
// last segment it completed, and one that completed none has a row and no
// latency.
func Test_soak_tables_show_soaks_of_unequal_length(t *testing.T) {
	rep := soakReport("2026-11-22", "ddd4444")
	rep.Targets[1].Soaks[0] = stoppedAfter(2)

	md := rep.markdown()
	assert.Contains(t, md, "`mixed/traffic/persist=off/c=16`, 4 segments of 10 min asked for")
	assert.Contains(t, md, "| localstack | 2 of 4, stopped | 50.0 / 50.0 | 40.0 MiB / 30.0 MiB | n/a |")
	assert.Contains(t, md, "| Operation | gostack segment 1 | gostack segment 4 | localstack segment 1 | "+
		"localstack segment 2 |")

	rep.Targets[1].Soaks[0] = stoppedAfter(0)

	md = rep.markdown()
	assert.Contains(t, md, "| localstack | 0 of 4, stopped | n/a | n/a | n/a | n/a | 0 |")
	assert.Contains(t, md, "| Operation | gostack segment 1 | gostack segment 4 |\n")

	rep.Targets[0].Soaks[0] = stoppedAfter(0)
	md = rep.markdown()
	assert.Contains(t, md, "| gostack | 0 of 4, stopped | n/a | n/a | n/a | n/a | 0 |")
	assert.NotContains(t, md, "| Operation |")
	assert.False(t, result{rep: rep}.soaks(), "no soak that completed a segment to put on the page")
}

// soakTarget is a gostack result with one soak and the Problems lines a run
// would have written for it.
func soakTarget(run soakRun) targetResult {
	t := targetResult{Name: targetGostack, Soaks: []soakRun{run}}
	if run.Failed != "" {
		t.problem(soakProblemPrefix+run.ID, errors.New(run.Failed)) //nolint:err113 // a recorded error
	}

	t.noteSoak(run)

	return t
}

func soakWithErrors(run soakRun, n int) soakRun {
	run.Segments[0].Ops = map[string]opStats{opMixedReceive: {Count: 10, Errors: n}}

	return run
}

// A soak is compared by what it did, not by the text of its Problems lines: a
// head soak that stopped where the base's did not fails, even when the base had
// a soak error too, and a soak's errors fail as an operation's do.
func Test_soak_problems(t *testing.T) {
	full := func() soakRun { return soakOf(1, 2, 3, 4) }
	want := expectation{same: true}
	segments, errs := []string{whatSegments}, []string{whatSoakErrors}

	for _, tt := range []struct {
		name       string
		base, head soakRun
		fails      []string
	}{
		{name: "clean", base: full(), head: full()},
		{
			name: "a dead head beside a base with one error", base: soakWithErrors(full(), 1), head: stoppedAfter(0),
			fails: segments,
		},
		{name: "a head that stopped where the base did not", base: full(), head: stoppedAfter(2), fails: segments},
		{name: "both stopped, the head sooner", base: stoppedAfter(3), head: stoppedAfter(1), fails: segments},
		{name: "both stopped, the head later", base: stoppedAfter(1), head: stoppedAfter(3)},
		{name: "head-only errors", base: full(), head: soakWithErrors(full(), 1), fails: errs},
		{name: "errors on both sides", base: soakWithErrors(full(), 2), head: soakWithErrors(full(), 15)},
		{name: "far more errors", base: soakWithErrors(full(), 2), head: soakWithErrors(full(), 25), fails: errs},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var failed []string

			for _, p := range compareProblems(soakTarget(tt.base), soakTarget(tt.head), want) {
				assert.Equal(t, soakProblemPrefix+tt.head.ID, p.cell, "a soak problem is the soak's, not the target's")

				if p.fails {
					failed = append(failed, p.what)
				}
			}

			assert.Equal(t, tt.fails, failed)
		})
	}

	missing := compareProblems(soakTarget(full()), targetResult{Name: targetGostack}, want)
	require.Len(t, missing, 1)
	assert.Equal(t, whatMissing, missing[0].what)
	assert.True(t, missing[0].fails)

	quick := compareProblems(soakTarget(full()), targetResult{Name: targetGostack}, expectation{})
	assert.Empty(t, quick, "a head of another profile was not asked for the soak")
}

// A soak result is never the base of another profile's result, nor another
// profile's result the base of a soak: as the newest base it would drop the slim
// image, startup, idle memory and first use from the comparison.
func Test_a_soak_result_is_the_base_of_a_soak_result_only(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(t.TempDir())

	put := func(name, when, profile string) {
		rep := testReport(hostA, testCell(cellID, 800, 10000, 2700, 50*bytesPerMiB))
		rep.Time, rep.Commit, rep.Profile = when, name, profile
		raw, err := jsonMarshal(rep)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name+".json"), raw, fileMode))
	}

	put("full", "2026-11-10T10:00:00Z", profileFull)
	put("soak", "2026-11-12T10:00:00Z", profileSoak)

	for _, tt := range []struct{ head, base string }{
		{head: profileFull, base: "full"},
		{head: profileSoak, base: "soak"},
	} {
		head := testReport(hostA)
		head.Profile = tt.head

		base, found, err := newestComparable(t.Context(), dir, filepath.Join(t.TempDir(), "head.json"), head)
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, tt.base, base.Commit, "the base of a %s result", tt.head)
	}
}

// The page draws a service from a soak result only when no other result
// measured it: a soak result has no slim image.
func Test_page_draws_a_service_from_a_soak_result_last(t *testing.T) {
	dir := t.TempDir()
	full := soakReport("2026-11-21", "ccc3333")
	full.Profile = profileFull

	for i := range full.Targets {
		full.Targets[i].Soaks = nil
	}

	writeResult(t, dir, full)
	writeResult(t, dir, soakReport("2026-11-22", "ddd4444"))

	page := renderResults(t, dir)
	assert.Contains(t, page, "| mixed | 2026-11-21 |", "the mixed cells come from the full result")
	assert.Contains(t, page, "## Soak\n\nResult [`2026-11-22-ddd4444`]")
}
