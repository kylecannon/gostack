package main

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The soak profile runs the soak workload's cell for -soak-segments segments of
// -soak-segment each, back to back, on one container of each target, and keeps
// every segment: its operations, its cycles and the target's memory and CPU over
// it. A leak shows as memory that keeps rising from one segment to the next while
// the work stays the same; the cell deletes what it made at the end of each
// segment, so what the target holds at the end of a segment is what it keeps.

const (
	profileSoak = "soak"

	defaultSoakSegments = 30
	defaultSoakSegment  = 2 * time.Minute

	secondsPerMin = 60

	// minSlopePoints is the segments after the first a growth rate needs.
	minSlopePoints = 2
)

// soakWorkload is a workload the soak profile runs on one container for its
// whole length, and whose cells it lists. soakCell is the cell it soaks.
type soakWorkload interface {
	soakCell() cellSpec
}

// soakRun is the soak of one cell on one target.
type soakRun struct {
	ID             string   `json:"id"`
	Spec           cellSpec `json:"spec"`
	SegmentSeconds float64  `json:"segment_seconds"`
	// Planned is the segments the soak was asked for, and Segments the ones that
	// completed. Failed is the error that ended the soak before its last
	// segment, when one did.
	Planned  int           `json:"planned_segments"`
	Segments []soakSegment `json:"segments"`
	Failed   string        `json:"failed,omitempty"`
}

// soakProblemPrefix starts the Problems line of a soak. compare reads a soak
// from the soak itself, with both sides' figures, and not from those lines.
const soakProblemPrefix = "soak "

// stopped reports whether the soak ended before its last segment.
func (s soakRun) stopped() bool { return s.Failed != "" || len(s.Segments) < s.Planned }

// segmentsText says how many segments of the soak completed, and whether it
// stopped short.
func (s soakRun) segmentsText() string {
	if s.stopped() {
		return fmt.Sprintf("%d of %d, stopped", len(s.Segments), max(s.Planned, len(s.Segments)))
	}

	return strconv.Itoa(len(s.Segments))
}

// soakSegment is one segment of a soak: what the load generator timed over it,
// with the target's usage, and when it ended.
type soakSegment struct {
	runResult

	// AtSeconds is the time from the start of the soak's first segment to the end
	// of this one.
	AtSeconds float64 `json:"at_seconds"`
}

// soakAll soaks each soak workload once on every side, the order of the sides
// alternating from one workload to the next.
func (r *runner) soakAll(ctx context.Context, sides []target, res []targetResult) {
	var round int

	for _, w := range workloads {
		sw, ok := w.(soakWorkload)
		if !ok || len(r.opts.services) > 0 && !slices.Contains(r.opts.services, w.Service()) {
			continue
		}

		for _, s := range roundOrder(round, len(sides)) {
			run, err := r.soak(ctx, sides[s], sw.soakCell())
			if err != nil {
				run.Failed = err.Error()
			}

			res[s].problem(soakProblemPrefix+run.ID, err)
			res[s].noteSoak(run)
			res[s].Soaks = append(res[s].Soaks, run)
		}

		round++
	}
}

// soak runs the cell's segments on one container of the target.
func (r *runner) soak(ctx context.Context, t target, spec cellSpec) (soakRun, error) {
	run := soakRun{
		ID: spec.id(), Spec: spec, SegmentSeconds: r.opts.soakSegment.Seconds(), Planned: r.opts.soakSegments,
	}

	inst, _, err := r.start(ctx, t, spec.containerArgs()...)
	if err != nil {
		return run, err
	}

	defer inst.stop(ctx)

	timeout := timeoutFor(spec, r.opts.soakSegment)
	args := append(append([]string{commandCell}, spec.loadgenArgs()...), "-duration", r.opts.soakSegment.String())

	run.Segments, err = runSegments(ctx, r.opts.soakSegments, time.Now(), func(ctx context.Context, i int) (runResult,
		error,
	) {
		r.logf("%s: %s: soak segment %d of %d, load average %s", t.label(), run.ID, i+1, r.opts.soakSegments,
			loadAverage(ctx))

		var seg runResult

		used, segErr := r.sampled(ctx, inst.name, func(ctx context.Context) error {
			return r.loadgen(ctx, inst.name, timeout, &seg, args...)
		})
		seg.Usage = used

		if segErr == nil {
			segErr = inst.alive(ctx)
		}

		return seg, segErr
	})

	return run, err
}

// runSegments runs n segments one after the other and keeps each, with the time
// from began to its end. It stops at the first segment that fails, which it does
// not keep, and says which it was.
func runSegments(ctx context.Context, n int, began time.Time,
	segment func(ctx context.Context, i int) (runResult, error),
) ([]soakSegment, error) {
	var out []soakSegment

	for i := range n {
		err := ctx.Err()
		if err != nil {
			return out, fmt.Errorf("segment %d of %d: interrupted: %w", i+1, n, err)
		}

		run, err := segment(ctx, i)
		if err != nil {
			return out, fmt.Errorf("segment %d of %d: %w", i+1, n, err)
		}

		out = append(out, soakSegment{AtSeconds: time.Since(began).Seconds(), runResult: run})
	}

	return out, nil
}

// noteSoak records in Problems every operation of a segment that reported
// errors.
func (t *targetResult) noteSoak(run soakRun) {
	for i, seg := range run.Segments {
		for _, op := range slices.Sorted(maps.Keys(seg.Ops)) {
			if stats := seg.Ops[op]; stats.Errors > 0 {
				t.Problems = append(t.Problems, fmt.Sprintf("%s%s: segment %d: %s: %d errors in %d operations",
					soakProblemPrefix, run.ID, i+1, op, stats.Errors, stats.Count+stats.Errors))
			}
		}
	}
}

// soak is the target's soak of the cell id.
func (t *targetResult) soak(id string) (soakRun, bool) {
	i := slices.IndexFunc(t.Soaks, func(s soakRun) bool { return s.ID == id })
	if i < 0 {
		return soakRun{}, false
	}

	return t.Soaks[i], true
}

// rssGrowth is how fast the resident set rose over the soak, in bytes an hour:
// the least-squares slope of each segment's end RSS against its end time, from
// the end of the first segment on, since the first holds the target warming up.
// It reports false with fewer than two segments after the first.
func (s soakRun) rssGrowth() (float64, bool) {
	if len(s.Segments) < 1+minSlopePoints {
		return 0, false
	}

	points := s.Segments[1:]

	var sumX, sumY float64

	for _, p := range points {
		sumX += p.AtSeconds
		sumY += float64(p.Usage.EndRSSBytes)
	}

	n := float64(len(points))
	meanX, meanY := sumX/n, sumY/n

	var num, den float64

	for _, p := range points {
		dx := p.AtSeconds - meanX
		num += dx * (float64(p.Usage.EndRSSBytes) - meanY)
		den += dx * dx
	}

	if den == 0 {
		return 0, false
	}

	return num / den * secondsPerHour, true
}

// errors is the failed operations of every segment.
func (s soakRun) errors() int {
	total := 0
	for _, seg := range s.Segments {
		total += seg.opErrors()
	}

	return total
}

// soakTables writes the soak of every target that has one: a row a target, the
// latency of each operation in the first segment and the last, and every
// segment, folded.
func soakTables(b *strings.Builder, targets []targetResult) {
	var runs []soakSide

	for _, t := range targets {
		for _, run := range t.Soaks {
			runs = append(runs, soakSide{t.Name, run})
		}
	}

	if len(runs) == 0 {
		b.WriteString("No soak run.\n\n")

		return
	}

	soakSummary(b, runs)

	// A soak that stopped in its first segment has no latency and no segment.
	runs = slices.DeleteFunc(runs, func(s soakSide) bool { return len(s.run.Segments) == 0 })
	if len(runs) == 0 {
		b.WriteString("\n")

		return
	}

	soakLatency(b, runs)
	soakSegments(b, runs)
}

// soakSide is the soak of one target.
type soakSide struct {
	name string
	run  soakRun
}

// soakSummary writes a row a target: the first segment against the last it
// completed, and the RSS growth.
func soakSummary(b *strings.Builder, runs []soakSide) {
	first := runs[0].run
	fmt.Fprintf(b, "`%s`, %d segments of %s asked for, back to back on one container of each target; Segments "+
		"counts those that completed, and last is the last of them. The cell deletes what it made at the end of "+
		"each segment and fails the segment when it cannot, so memory that keeps rising across segments is the "+
		"target's own. RSS growth is the least-squares slope of the RSS at the end of each segment from the end "+
		"of the first on; the first holds the target warming up.\n\n",
		first.ID, max(first.Planned, len(first.Segments)), minutes(first.SegmentSeconds))

	b.WriteString("| Target | Segments | Cycles/s, first / last | RSS, end of first / end of last | RSS growth | " +
		"CPU, first / last | Errors |\n|---|---:|---:|---:|---:|---:|---:|\n")

	for _, s := range runs {
		segs := s.run.Segments
		if len(segs) == 0 {
			fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %d |\n", s.name, s.run.segmentsText(), noValue, noValue,
				noValue, noValue, s.run.errors())

			continue
		}

		head, tail := segs[0], segs[len(segs)-1]
		growth := noValue

		if g, ok := s.run.rssGrowth(); ok {
			growth = growthText(g)
		}

		fmt.Fprintf(b, "| %s | %s | %.1f / %.1f | %s / %s | %s | %.1f%% / %.1f%% | %d |\n", s.name,
			s.run.segmentsText(), head.CyclesPerSec, tail.CyclesPerSec, mib(head.Usage.EndRSSBytes),
			mib(tail.Usage.EndRSSBytes), growth, head.Usage.CPUPercent, tail.Usage.CPUPercent, s.run.errors())
	}
}

// growthText writes an RSS growth in bytes an hour as MiB an hour, signed, to a
// tenth, with no sign on a growth that rounds to zero.
func growthText(bytesPerHour float64) string {
	text := fmt.Sprintf("%+.1f", bytesPerHour/bytesPerMiB)
	if text == "-0.0" || text == "+0.0" {
		text = "0.0"
	}

	return text + " MiB/h"
}

// soakLatency writes each operation's latency in the first segment and the last
// each target completed, which the header names.
func soakLatency(b *strings.Builder, runs []soakSide) {
	b.WriteString("\nLatency of each operation in the first segment and the last, p50 / p99 in milliseconds.\n\n")
	b.WriteString("| Operation |")

	for _, s := range runs {
		fmt.Fprintf(b, " %s segment 1 | %s segment %d |", s.name, s.name, len(s.run.Segments))
	}

	b.WriteString("\n|---|" + strings.Repeat("---:|---:|", len(runs)) + "\n")

	for _, op := range soakOps(runs[0].run) {
		b.WriteString("| " + op + " |")

		for _, s := range runs {
			segs := s.run.Segments
			fmt.Fprintf(b, " %s | %s |", segmentLatency(segs[0], op), segmentLatency(segs[len(segs)-1], op))
		}

		b.WriteString("\n")
	}
}

// soakSegments writes every segment of each target, folded.
func soakSegments(b *strings.Builder, runs []soakSide) {
	b.WriteString("\n<details>\n<summary>Every segment</summary>\n\n| Target | Segment | End | Cycles/s | RSS at " +
		"end | Peak RSS | CPU | Errors |\n|---|---:|---:|---:|---:|---:|---:|---:|\n")

	for _, s := range runs {
		for i, seg := range s.run.Segments {
			fmt.Fprintf(b, "| %s | %d | %s | %.1f | %s | %s | %.1f%% | %d |\n", s.name, i+1, minutes(seg.AtSeconds),
				seg.CyclesPerSec, mib(seg.Usage.EndRSSBytes), mib(seg.Usage.PeakRSSBytes), seg.Usage.CPUPercent,
				seg.opErrors())
		}
	}

	b.WriteString("\n</details>\n\n")
}

// soakOps lists the operations of a soak in its workload's order.
func soakOps(run soakRun) []string {
	cells := make([]cellResult, 0, len(run.Segments))
	for _, seg := range run.Segments {
		ops := map[string]opSpread{}
		for op := range seg.Ops {
			ops[op] = opSpread{}
		}

		cells = append(cells, cellResult{Ops: ops})
	}

	return orderedOps(run.Spec.Service, run.Spec.Workload, cells)
}

// segmentLatency is the p50 and p99 of an operation in a segment.
func segmentLatency(seg soakSegment, op string) string {
	stats, ok := seg.Ops[op]
	if !ok || stats.Count == 0 {
		return noValue
	}

	return fmt.Sprintf("%.2f / %.2f", float64(stats.P50us)/microsPerMilli, float64(stats.P99us)/microsPerMilli)
}

// minutes writes seconds as whole minutes, or seconds under one.
func minutes(s float64) string {
	if s < secondsPerMin {
		return strconv.FormatFloat(math.Round(s), 'f', -1, 64) + " s"
	}

	return strconv.FormatFloat(math.Round(s/secondsPerMin), 'f', -1, 64) + " min"
}
