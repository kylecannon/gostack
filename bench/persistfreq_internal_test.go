package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_a_persist_only_target_runs_no_footprint_and_no_agentic_cycle(t *testing.T) {
	full, ok := profileOf(profileFull)
	require.True(t, ok)

	reference := target{name: targetLocalstackPersist, persistable: true, persistOnly: true}
	gostack := target{name: targetGostack, persistable: true}

	assert.False(t, reference.runsFootprint(full))
	assert.False(t, reference.runsAgentic(full))
	assert.True(t, gostack.runsFootprint(full))
	assert.True(t, gostack.runsAgentic(full))
}

func Test_persistence_on_cells_save_every_second(t *testing.T) {
	on := objectsCell(s3Payload64KiB, persistEnvS3, levelLow)
	off := objectsCell(s3Payload64KiB, "", levelLow)

	assert.Contains(t, on.containerArgs(), "PERSIST_FREQUENCY=1")
	assert.NotContains(t, off.containerArgs(), "PERSIST_FREQUENCY=1")
}

func Test_compare_skips_persistence_on_cells_measured_at_another_save_frequency(t *testing.T) {
	persisting := testCell(cellID, 800, 13000, 2700, 50*bytesPerMiB)
	persisting.Spec.PersistEnv = "PERSIST_SQS"

	slower := testCell(cellID, 1000, 13000, 2700, 50*bytesPerMiB)
	slower.Spec.PersistEnv = "PERSIST_SQS"

	// The base has no recorded frequency, so it ran at the default of 10 s.
	base := testReport(hostA, persisting)
	head := testReport(hostA, slower)
	head.Settings.PersistFrequency = persistFrequencySeconds

	out, err := compared(t, base, head)
	require.NoError(t, err, out)
	assert.Contains(t, out, "another frequency")

	head.Settings.PersistFrequency = 0

	_, err = compared(t, base, head)
	require.ErrorIs(t, err, errRegression, "the same frequency is still compared")
}

func Test_compare_holds_persistence_off_cells_at_another_save_frequency(t *testing.T) {
	base := testReport(hostA, testCell(cellID, 800, 13000, 2700, 50*bytesPerMiB))
	head := testReport(hostA, testCell(cellID, 1000, 13000, 2700, 50*bytesPerMiB))
	head.Settings.PersistFrequency = persistFrequencySeconds

	_, err := compared(t, base, head)
	require.ErrorIs(t, err, errRegression, "a persistence-off cell does not save")
}

func Test_a_result_records_the_save_frequency_its_cells_ran_at(t *testing.T) {
	assert.Equal(t, persistFrequencySeconds, (&options{}).settings().PersistFrequency)
	assert.Equal(t, c1MinOps, (&options{}).settings().C1MinOps)
}

func Test_flags_hold_a_persistence_on_cell_against_localstack_persist_alone(t *testing.T) {
	rep := withPersistReference(s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 1000, 2000), 50_000)
	rep.Targets = slices.DeleteFunc(rep.Targets, func(t targetResult) bool { return t.Name == targetLocalstack })

	var b strings.Builder

	rep.flags(&b)

	assert.Contains(t, b.String(), "persist=on")
}

func Test_flags_fall_back_to_localstack_when_the_localstack_persist_cell_failed(t *testing.T) {
	rep := withPersistReference(s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 1000, 2000), 50_000)

	for i := range rep.Targets {
		if rep.Targets[i].Name == targetLocalstackPersist {
			rep.Targets[i].Cells[0].Problem = "container exited"
		}
	}

	var b strings.Builder

	rep.flags(&b)

	// The persistence-off twin on LocalStack runs the put in 2 ms; 1000 ms is flagged against it.
	assert.Contains(t, b.String(), "persist=on")
}
