package main

import (
	"context"
	"errors"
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
	run := soakRun{ID: mixedCell(levelMid).id(), Spec: mixedCell(levelMid), SegmentSeconds: 600}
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
			assert.Contains(t, page, "| gostack | 4 | 50.0 / 50.0 | 40.0 MiB / 30.0 MiB | +0.0 MiB/h |")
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
