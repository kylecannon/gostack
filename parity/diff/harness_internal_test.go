package main

import (
	"bytes"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/dynamodb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// plantedMessage is the error message the planted server rewrites.
const plantedMessage = "The conditional request failed"

// newServer serves an in-process gostack with DynamoDB on a loopback port.
// wrap, when set, sits between the client and the gateway.
func newServer(t *testing.T, wrap func(http.Handler) http.Handler) string {
	t.Helper()

	provider := dynamodb.New(func() dynamodb.Settings { return dynamodb.Settings{} }, func(string) {})
	t.Cleanup(func() { provider.Registration().Close(t.Context()) })

	gw, err := gateway.New(
		func() gateway.Settings { return gateway.Settings{Listen: []string{"0.0.0.0:4566"}} },
		[]service.Registration{provider.Registration()}, nil, nil,
	)
	require.NoError(t, err)

	h := gw.Handler()
	if wrap != nil {
		h = wrap(h)
	}

	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)

	return srv.URL
}

// plant rewrites one error message in every response body, the scratch build
// the harness must catch.
func plant(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)

		body := bytes.ReplaceAll(rec.Body.Bytes(), []byte(plantedMessage), []byte(plantedMessage+" (planted)"))
		maps.Copy(w.Header(), rec.Header())

		w.Header().Del("Content-Length")
		w.Header().Del("X-Amz-Crc32")
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	})
}

// runAgainst runs the harness on two endpoints with the given case filter and
// generated count, and returns the verdict.
func runAgainst(t *testing.T, a, b, filter string, generated int) *verdict {
	t.Helper()

	opts := &options{
		services: []string{"dynamodb"}, aEndpoint: a, bEndpoint: b, workers: 4,
		knownDir: t.TempDir(), outDir: t.TempDir(), filter: regexp.MustCompile(filter),
		corpus: corpusOptions{generated: generated, seedBase: 1},
	}

	v, err := execute(t.Context(), opts, io.Discard, io.Discard)
	require.NoError(t, err)

	report, err := os.ReadFile(filepath.Join(opts.outDir, "report.md"))
	require.NoError(t, err)
	assert.Contains(t, string(report), "# Differential parity report")

	return v
}

func Test_execute(t *testing.T) {
	t.Run("two servers of one build differ nowhere", func(t *testing.T) {
		v := runAgainst(t, newServer(t, nil), newServer(t, nil), "", 40)

		for _, d := range v.New {
			t.Errorf("%s %s: %v", d.ID, d.Op, d.Paths)
		}

		assert.Empty(t, v.Stale)
	})

	t.Run("a planted message is found", func(t *testing.T) {
		v := runAgainst(t, newServer(t, nil), newServer(t, plant), "transact|legacy/expected|gen/condition", 40)

		require.NotEmpty(t, v.New)

		var top int

		for _, d := range v.New {
			require.NotNil(t, d.B.Error, d.ID)
			assert.Contains(t, compact(d.B.Error), "(planted)", d.ID)

			for _, p := range d.Paths {
				assert.True(t, strings.HasSuffix(p, "Message"), "%s: %s", d.ID, p)
			}

			if slices.Contains(d.Paths, ".Error.Message") {
				top++
			}
		}

		assert.Positive(t, top, "a difference in the top-level error message")
	})
}

func Test_generators(t *testing.T) {
	url := newServer(t, nil)
	sd := newSide("a", url)

	_, err := sd.ddb.ListTables(t.Context(), nil)
	require.NoError(t, err)

	fixture := newSession(sd, "dynamodb")
	fixture.run(t.Context(), &Case{Body: buildFixture})

	for _, g := range generators {
		t.Run(g.lang, func(t *testing.T) {
			var ok, failed int

			for seed := uint64(1); seed <= 200; seed++ {
				first := newSession(sd, "dynamodb").run(t.Context(), g.build(seed))
				again := newSession(sd, "dynamodb").run(t.Context(), g.build(seed))
				require.Equal(t, first, again, "seed %d", seed)

				for _, c := range first {
					if c.Phase != phaseBody {
						continue
					}

					if c.Answer.Error != nil {
						failed++
					} else {
						ok++
					}
				}
			}

			assert.Positive(t, ok, "valid inputs")
			assert.Positive(t, failed, "invalid inputs")
			t.Logf("%s: %d answered, %d refused", g.lang, ok, failed)
		})
	}
}

func Test_judge(t *testing.T) {
	const idA = "x/a#1"

	diffs := []Difference{{ID: idA, Case: "x/a"}, {ID: "x/b#2", Case: "x/b"}}
	known := map[string]*Known{
		idA:     {ID: idA, Reason: reasonUnbuilt},
		"x/c#1": {ID: "x/c#1", Reason: reasonUnbuilt},
		"x/d#1": {ID: "x/d#1", Reason: reasonUnbuilt},
	}

	v := judge(diffs, known, map[string]bool{"x/a": true, "x/b": true, "x/c": true})

	require.Len(t, v.New, 1)
	assert.Equal(t, "x/b#2", v.New[0].ID)
	require.Len(t, v.Known, 1)
	assert.Equal(t, reasonUnbuilt, v.Known[0].Known.Reason)
	require.Len(t, v.Stale, 1, "x/d did not run, so its entry is not stale")
	assert.Equal(t, "x/c#1", v.Stale[0].ID)
	assert.True(t, v.failed())
	assert.False(t, (&verdict{Known: v.Known}).failed())
}

func Test_parseKnown(t *testing.T) {
	tests := []struct {
		name    string
		give    string
		wantErr string
	}{
		{name: "every reason", give: "- id: a#1\n  reason: unbuilt\n- id: a#2\n  reason: localstack-crash\n" +
			"- id: a#3\n  reason: aws-documented\n  document: https://docs.aws.amazon.com/x\n"},
		{name: "empty file", give: ""},
		{name: "unknown reason", give: "- id: a#1\n  reason: flaky\n", wantErr: `reason "flaky"`},
		{name: "documented needs a document", give: "- id: a#1\n  reason: aws-documented\n", wantErr: "needs a document"},
		{name: "id names a call", give: "- id: a\n  reason: unbuilt\n", wantErr: "<case>#<call>"},
		{name: "unknown field", give: "- id: a#1\n  reason: unbuilt\n  why: x\n", wantErr: "why"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseKnown([]byte(tt.give))
			if tt.wantErr == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func Test_committedKnown(t *testing.T) {
	_, err := loadKnown("known", []string{"dynamodb"})
	require.NoError(t, err)
}

func Test_normalize(t *testing.T) {
	const tableID = "TableId"

	tree := toTree(map[string]any{
		"Table": map[string]any{
			tableID:           "8c1f",
			"LatestStreamArn": "arn:aws:dynamodb:us-east-1:000000000000:table/t/stream/2026-11-30T23:00:00.000",
			"TableName":       "t",
		},
		"Item": map[string]any{"s": str("x"), "set": strSet("b", "a", "c"), "n": numSet("2", "10")},
	})

	got := normalize("dynamodb", tree)

	want := map[string]any{
		"Table": map[string]any{
			tableID:           normalized,
			"LatestStreamArn": "arn:aws:dynamodb:us-east-1:000000000000:table/t/stream/" + normalized,
			"TableName":       "t",
		},
		"Item": map[string]any{
			"s": map[string]any{"S": "x"}, "set": map[string]any{"SS": []any{"a", "b", "c"}},
			"n": map[string]any{"NS": []any{"10", "2"}},
		},
	}
	require.Equal(t, want, got)
	other, ok := normalize("sqs", map[string]any{tableID: "8c1f"}).(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "8c1f", other[tableID], "a rule applies to its own service only")
}

func Test_diffPaths(t *testing.T) {
	a := map[string]any{"x": []any{"1", "2"}, "y": "same", "z": "a"}
	b := map[string]any{"x": []any{"1", "3"}, "y": "same", "w": "b"}

	assert.Equal(t, []string{".w: only b has it", ".x[1]", ".z: only a has it"}, diffPaths(a, b, "", nil))
	assert.Empty(t, diffPaths(a, a, "", nil))
	assert.Equal(t, []string{".x: a has 1 entries, b has 2"},
		diffPaths(map[string]any{"x": []any{1}}, map[string]any{"x": []any{1, 2}}, "", nil))
}

func Test_tableName(t *testing.T) {
	name := tableName("dynamodb/gen/update/seed=12")
	assert.Equal(t, "d-gen-update-seed-12", name)
	assert.False(t, strings.ContainsAny(name, "/= "))
}
