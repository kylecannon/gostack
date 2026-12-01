package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_page_shows_a_p99_over_few_samples_as_max_and_leaves_it_out_of_the_summary(t *testing.T) {
	rep := s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 1000, 2000)

	// gostack's put at c=1 had a run of 40 timings, and LocalStack's get at c=16
	// has no per-run count at all, as in a result written before min_count.
	for i, c := range rep.Targets[0].Cells {
		if c.Spec.Concurrency == levelLow {
			op := c.Ops[opPutObject]
			op.MinCount = 40
			op.P99us = around(24000)
			rep.Targets[0].Cells[i].Ops[opPutObject] = op
		}
	}

	for i, c := range rep.Targets[1].Cells {
		if c.Spec.Concurrency == levelMid {
			op := c.Ops[opGetObject]
			op.MinCount = 0
			rep.Targets[1].Cells[i].Ops[opGetObject] = op
		}
	}

	dir := t.TempDir()
	writeResult(t, dir, rep)

	page := renderResults(t, dir)

	// The p99 reads max, the p50 and its reduction are unchanged, and the p99
	// reduction is the no-value mark.
	assert.Contains(t, page, "| put | 1 | 1.00 | max 24.00 | 2.00 | 8.00 | 50.0% | n/a |")
	assert.Contains(t, page, "| get | 16 | 0.10 | 0.40 | 0.10 | max 0.40 | 0.0% | n/a |")
	// Six comparisons carry a p50; two of them have no p99 to count.
	assert.Contains(t, page, "| s3 | 2026-11-18 | 25.0% (6) |")
	assert.Contains(t, page, " | 25.0% (4) | ")
}

func Test_page_reads_the_committed_results_and_shows_their_p99_as_max(t *testing.T) {
	results, skipped, err := loadResults("results")
	require.NoError(t, err)
	require.NotEmpty(t, results)

	page := selectResults(results, skipped, codeServices()).markdown("../bench/results")

	// A committed result has no per-run counts, so none of its p99s can be shown.
	assert.Contains(t, page, "max ")
}
