package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	persistReferenceImage = "gresau/localstack-persist:4.14.0"
	profileFlag           = "-profile"
)

// withPersistReference adds a localstack-persist target to the report, holding
// the persistence-on cell of gostack at the given put p50 and the cell's id.
func withPersistReference(rep report, putP50 float64) report {
	persisting := objectsCell(s3Payload64KiB, persistEnvS3, levelLow)

	rep.Targets = append(rep.Targets, targetResult{
		Name: targetLocalstackPersist, Image: persistReferenceImage,
		Cells: []cellResult{s3Cell(persisting, putP50, 100, 200*bytesPerMiB, 250*bytesPerMiB)},
	})

	return rep
}

func Test_cellsFor_gives_a_persist_only_target_the_persistence_on_cells_alone(t *testing.T) {
	reference := target{name: targetLocalstackPersist, persistable: true, persistOnly: true}

	for _, profile := range []string{profileFull, profileQuick} {
		all := cellsFor(profile, target{persistable: true})
		got := cellsFor(profile, reference)

		var want []string

		for _, c := range all {
			if c.persists() {
				want = append(want, c.id())
			}
		}

		var ids []string

		for _, c := range got {
			ids = append(ids, c.id())
		}

		require.NotEmpty(t, want, profile)
		assert.Equal(t, want, ids, "%s: every persistence-on cell the gostack targets run, and no other", profile)
	}
}

func Test_options_default_the_full_profile_to_a_pinned_localstack_persist_image(t *testing.T) {
	opts, err := parseOptions([]string{profileFlag, profileFull})
	require.NoError(t, err)

	var found *target

	for i := range opts.targets {
		if opts.targets[i].name == targetLocalstackPersist {
			found = &opts.targets[i]
		}
	}

	require.NotNil(t, found, "the full profile measures localstack-persist")
	assert.Equal(t, persistReferenceImage, found.image)
	assert.True(t, found.persistOnly)

	_, tag, ok := strings.Cut(found.image, ":")
	require.True(t, ok)
	assert.NotEqual(t, "latest", tag, "an exact tag, so a result names what it measured")

	quick, err := parseOptions([]string{profileFlag, profileQuick})
	require.NoError(t, err)
	assert.Len(t, quick.targets, 1, "the quick profile stays on gostack")
}

func Test_page_holds_persistence_on_cells_against_localstack_persist(t *testing.T) {
	dir := t.TempDir()
	// gostack's persistence-on put is 1000 ms; localstack-persist's is 2000 ms.
	writeResult(t, dir, withPersistReference(s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 1000, 2000), 2_000_000))

	page := renderResults(t, dir)

	assert.Contains(t, page, "## Persistence on, against localstack-persist")
	assert.Contains(t, page, "| s3 | 2026-11-18 | `"+persistReferenceImage+"` | 25.0% (2) |")
	assert.Contains(t, page, "### s3/objects, persistence on")
	assert.Contains(t, page,
		"| Operation | c | gostack p50 | gostack p99 | localstack-persist p50 | localstack-persist p99 |")
	assert.Contains(t, page, "| put | 1 | 1000.00 | 4000.00 | 2000.00 | 8000.00 | 50.0% | 50.0% |")
	assert.Contains(t, page, "gostack peak RSS | localstack-persist peak RSS")

	// The persistence-off rows keep LocalStack as their reference.
	assert.Contains(t, page, "| put | 16 | 1.00 | 4.00 | 2.00 | 8.00 | 50.0% | 50.0% |")
	assert.Contains(t, page, "| Operation | c | gostack p50 | gostack p99 | LocalStack p50 | LocalStack p99 |")
	assert.Contains(t, page, "| s3 | 2026-11-18 | 25.0% (6) |", "the persistence-off summary does not count them")
}

func Test_flags_hold_a_persistence_on_cell_against_localstack_persist_when_it_has_one(t *testing.T) {
	rep := withPersistReference(s3PageReport("2026-11-18", "10:00:00Z", "aaa1111", 1000, 2000), 900_000)

	// Against LocalStack's 2 ms the persistence-on put (1000 ms) is flagged; against
	// localstack-persist's 900 ms it is not.
	var b strings.Builder

	rep.flags(&b)

	assert.NotContains(t, b.String(), "persist=on")
}

func Test_page_renders_results_with_no_persistence_reference(t *testing.T) {
	results, skipped, err := loadResults("results")
	require.NoError(t, err)

	page := selectResults(results, skipped, codeServices()).markdown("../bench/results")

	assert.Contains(t, page, "## Persistence on, against localstack-persist")

	for _, r := range results {
		_, has := r.rep.target(targetLocalstackPersist)
		if has {
			continue
		}

		for _, service := range codeServices() {
			assert.Empty(t, pairPersistCells(r.rep, service), "%s has no localstack-persist rows", r.name)
		}
	}

	assert.Contains(t, renderResults(t, t.TempDir()),
		"| s3 | not measured yet |"+strings.Repeat(" n/a |", persistColumns-summaryLeadColumns)+"\n")
}
