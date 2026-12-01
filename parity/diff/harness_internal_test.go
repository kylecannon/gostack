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
	"strconv"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/dynamodb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// plantedMessage is the error message the planted server rewrites.
	plantedMessage = "The conditional request failed"
	// crcHeader is the body checksum a rewritten body no longer matches.
	crcHeader = "X-Amz-Crc32"
)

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
// the harness must catch. gostack sends no X-Amz-Crc32, so there is no
// checksum to drop; Test_wire covers the header.
func plant(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)

		body := bytes.ReplaceAll(rec.Body.Bytes(), []byte(plantedMessage), []byte(plantedMessage+" (planted)"))
		maps.Copy(w.Header(), rec.Header())

		w.Header().Del("Content-Length")
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	})
}

// runAgainst runs the harness on two endpoints with the given case filter and
// generated count, and returns the verdict.
func runAgainst(t *testing.T, a, b, filter string, generated int) *verdict {
	t.Helper()

	opts := testOptions(t, a, b, filter, generated)

	v, err := execute(t.Context(), opts, io.Discard, io.Discard)
	require.NoError(t, err)

	report, err := os.ReadFile(filepath.Join(opts.outDir, "report.md"))
	require.NoError(t, err)
	assert.Contains(t, string(report), "# Differential parity report")

	return v
}

func testOptions(t *testing.T, a, b, filter string, generated int) *options {
	t.Helper()

	return &options{
		services: []string{"dynamodb"}, aEndpoint: a, bEndpoint: b, workers: 4,
		knownDir: t.TempDir(), outDir: t.TempDir(), filter: regexp.MustCompile(filter),
		corpus: corpusOptions{generated: generated, seedBase: 1},
	}
}

// dead answers ListTables, so the warm-up passes, and closes the connection
// on every other call: a server that died after it started.
func dead(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("X-Amz-Target"), ".ListTables") {
			next.ServeHTTP(w, r)

			return
		}

		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	})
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
			inBody := func(p string) bool { return strings.HasPrefix(p, ".Wire.Body.") }
			assert.True(t, slices.ContainsFunc(d.Paths, inBody), "%s: the wire body differs too", d.ID)

			for _, p := range d.Paths {
				assert.True(t, strings.HasSuffix(strings.ToLower(p), "message"), "%s: %s", d.ID, p)
			}

			if slices.Contains(d.Paths, ".Error.Message") {
				top++
			}
		}

		assert.Positive(t, top, "a difference in the top-level error message")
	})

	t.Run("two dead servers are a run error, not a match", func(t *testing.T) {
		opts := testOptions(t, newServer(t, dead), newServer(t, dead), "legacy/expected", 0)

		_, err := execute(t.Context(), opts, io.Discard, io.Discard)
		require.ErrorIs(t, err, errNoAnswer)
	})

	t.Run("a filter that selects nothing is an error", func(t *testing.T) {
		opts := testOptions(t, "http://127.0.0.1:1", "http://127.0.0.1:1", "no such case", 0)

		_, err := execute(t.Context(), opts, io.Discard, io.Discard)
		require.ErrorIs(t, err, errNoCases)
	})
}

// Test_wire checks the wire comparison: a member the SDK does not decode is
// compared, the checksum and request id are compared for presence only, and
// numbers compare as values.
func Test_wire(t *testing.T) {
	s := newSession(&side{label: "a"}, serviceDynamoDB)
	answer := func(header http.Header, body string) any {
		w := s.wire("GetItem", &capture{status: http.StatusOK, header: header, body: []byte(body)})

		return toTree(Answer{Wire: w})
	}
	headers := func(crc, id string) http.Header {
		h := http.Header{"Content-Type": {"application/x-amz-json-1.0"}, "X-Amzn-Requestid": {id}}
		if crc != "" {
			h.Set(crcHeader, crc)
		}

		return h
	}

	base := answer(headers("1", "r1"), `{"Count": 1}`)
	assert.Empty(t, diffPaths(base, answer(headers("2", "r2"), `{"Count": 1.0}`), "", nil))
	assert.Equal(t, []string{".Wire.Headers." + crcHeader + ": only a has it"},
		diffPaths(base, answer(headers("", "r1"), `{"Count": 1}`), "", nil))
	assert.Equal(t, []string{".Wire.Body.Extra: only b has it"},
		diffPaths(base, answer(headers("1", "r1"), `{"Count": 1, "Extra": 0}`), "", nil))
}

func Test_setupFailure(t *testing.T) {
	failed := Call{Op: "CreateTable", Phase: phaseSetup, Answer: Answer{Error: &APIError{Code: "X"}}}
	ok := Call{Op: "CreateTable", Phase: phaseSetup}
	body := Call{Op: "PutItem", Phase: phaseBody, Answer: Answer{Error: &APIError{Code: "X"}}}

	c := &Case{Name: "c"}
	require.Error(t, setupFailure(c, []Call{failed}, []Call{failed}), "both sides failed setup")
	require.NoError(t, setupFailure(c, []Call{failed}, []Call{ok}), "one side: a difference, not a run error")
	require.NoError(t, setupFailure(c, []Call{ok, body}, []Call{ok, body}), "a body error is an answer")
	require.NoError(t, setupFailure(&Case{Name: "c", SetupMayFail: true}, []Call{failed}, []Call{failed}))
}

func Test_generators(t *testing.T) {
	url := newServer(t, nil)
	sd := newSide("a", url)

	_, err := sd.ddb.ListTables(t.Context(), nil)
	require.NoError(t, err)

	fixture := newSession(sd, "dynamodb")
	fixture.run(t.Context(), &Case{Setup: buildFixture})

	for _, g := range dynamodbGenerators {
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
	const (
		idA  = "x/a#1"
		idE  = "x/e#1"
		pin  = "ok 0123456789ab"
		op   = "PutItem"
		pin2 = "ValidationException ba9876543210"
	)

	diffs := []Difference{
		{ID: idA, Case: "x/a", Op: op, Pin: pin},
		{ID: "x/b#2", Case: "x/b", Op: op, Pin: pin},
		{ID: idE, Case: "x/e", Op: op, Pin: pin2},
	}
	known := map[string]*Known{
		idA:     {ID: idA, Op: op, A: pin, Reason: reasonUnbuilt},
		"x/c#1": {ID: "x/c#1", Op: op, A: pin, Reason: reasonUnbuilt},
		"x/d#1": {ID: "x/d#1", Op: op, A: pin, Reason: reasonUnbuilt},
		idE:     {ID: idE, Op: op, A: pin, Reason: reasonLocalStackCrash},
	}

	v := judge(diffs, known, map[string]bool{"x/a": true, "x/b": true, "x/c": true, "x/e": true})

	require.Len(t, v.New, 2)
	assert.Equal(t, "x/b#2", v.New[0].ID)
	assert.Equal(t, idE, v.New[1].ID, "side a's answer changed, so the entry does not cover it")
	assert.Equal(t, known[idE], v.New[1].Mismatch)
	require.Len(t, v.Known, 1)
	assert.Equal(t, reasonUnbuilt, v.Known[0].Known.Reason)
	require.Len(t, v.Stale, 2, "x/d did not run, so its entry is not stale")

	slices.SortFunc(v.Stale, func(a, b *staleEntry) int { return strings.Compare(a.ID, b.ID) })
	assert.Equal(t, "x/c#1", v.Stale[0].ID)
	assert.Equal(t, "no longer differs", v.Stale[0].Why)
	assert.Equal(t, idE, v.Stale[1].ID)
	assert.Contains(t, v.Stale[1].Why, pin2)
	assert.True(t, v.failed())
	assert.False(t, (&verdict{Known: v.Known}).failed())
}

func Test_pinOf(t *testing.T) {
	long := func(last string) *Answer {
		return &Answer{Output: map[string]any{"x": strings.Repeat("a", 2*maxShown) + last}}
	}

	pin, again := pinOf(long("b")), pinOf(long("b"))
	assert.Equal(t, pin, again, "a pin is deterministic")
	assert.NotEqual(t, pin, pinOf(long("c")), "a difference past what the report shows moves the pin")
	assert.True(t, strings.HasPrefix(pin, "ok "))
	assert.Equal(t, "none", pinOf(nil))
}

func Test_parseKnown(t *testing.T) {
	const pins = "  op: PutItem\n  a: ok 0123456789ab\n"

	tests := []struct {
		name    string
		give    string
		wantErr string
	}{
		{name: "every reason", give: "- id: a#1\n" + pins + "  reason: unbuilt\n- id: a#2\n" + pins +
			"  reason: localstack-crash\n- id: a#3\n" + pins +
			"  reason: aws-documented\n  document: https://docs.aws.amazon.com/x\n"},
		{name: "empty file", give: ""},
		{name: "unknown reason", give: "- id: a#1\n" + pins + "  reason: flaky\n", wantErr: `reason "flaky"`},
		{
			name: "documented needs a document", give: "- id: a#1\n" + pins + "  reason: aws-documented\n",
			wantErr: "needs a document",
		},
		{name: "id names a call", give: "- id: a\n" + pins + "  reason: unbuilt\n", wantErr: "<case>#<call>"},
		{name: "unknown field", give: "- id: a#1\n" + pins + "  reason: unbuilt\n  why: x\n", wantErr: "why"},
		{name: "pinned", give: "- id: a#1\n  reason: unbuilt\n", wantErr: "op and a must pin"},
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

// Test_committedKnown checks every committed entry against the corpus: its
// case exists, its call exists with the pinned operation, and gostack's
// answer there is the pinned one. A renamed case, a call that moved or a
// changed gostack answer fails here before a Docker run.
func Test_committedKnown(t *testing.T) {
	for svc, build := range corpusBuilders {
		t.Run(svc, func(t *testing.T) {
			known, err := loadKnown("known", []string{svc})
			require.NoError(t, err)

			if len(known) == 0 {
				return
			}

			c := build(corpusOptions{generated: defaultGenerated, seedBase: 1})
			byName := map[string]*Case{}

			for _, cs := range c.all() {
				byName[cs.Name] = cs
			}

			sd := newSide("a", newServer(t, nil))
			for _, cs := range c.first {
				newSession(sd, svc).run(t.Context(), cs)
			}

			for _, id := range slices.Sorted(maps.Keys(known)) {
				k := known[id]
				name, index, _ := strings.Cut(id, "#")
				cs, ok := byName[name]
				require.True(t, ok, "%s: no case %s", id, name)

				n, err := strconv.Atoi(index)
				require.NoError(t, err, id)

				calls := newSession(sd, svc).run(t.Context(), cs)
				require.True(t, n >= 1 && n <= len(calls), "%s: the case makes %d calls", id, len(calls))
				assert.Equal(t, k.Op, calls[n-1].Op, id)
				assert.Equal(t, k.A, pinOf(&calls[n-1].Answer), id)
			}
		})
	}
}

func Test_normalize(t *testing.T) {
	const (
		tableID = "TableId"
		table   = "Table"
		id      = "8c1f"
		itemKey = "Item"
	)

	tree := toTree(map[string]any{
		table: map[string]any{
			tableID:           id,
			"LatestStreamArn": "arn:aws:dynamodb:us-east-1:000000000000:table/t/stream/2026-11-30T23:00:00.000",
			"TableName":       "t",
		},
		itemKey: map[string]any{"s": str("x"), "set": strSet("b", "a", "c"), "n": numSet("2", "10")},
	})

	got := normalize("dynamodb", "DescribeTable", tree)

	want := map[string]any{
		table: map[string]any{
			tableID:           normalized,
			"LatestStreamArn": "arn:aws:dynamodb:us-east-1:000000000000:table/t/stream/" + normalized,
			"TableName":       "t",
		},
		itemKey: map[string]any{
			"s": map[string]any{"S": "x"}, "set": map[string]any{"SS": []any{"a", "b", "c"}},
			"n": map[string]any{"NS": []any{"10", "2"}},
		},
	}
	require.Equal(t, want, got)
	other, ok := normalize("sqs", "DescribeTable", map[string]any{table: map[string]any{tableID: id}}).(map[string]any)
	require.True(t, ok)
	assert.Equal(t, map[string]any{tableID: id}, other[table], "a rule applies to its own service only")

	item := toTree(map[string]any{itemKey: map[string]any{tableID: str("x"), "NextToken": str("y")}})
	assert.Equal(t, item, normalize("dynamodb", "ExecuteStatement", toTree(map[string]any{
		itemKey: map[string]any{tableID: str("x"), "NextToken": str("y")},
	})), "an item attribute named like a normalized member is compared")

	responses := map[string]any{"Responses": map[string]any{"t": []any{
		map[string]any{"k": map[string]any{"S": "b"}}, map[string]any{"k": map[string]any{"S": "a"}},
	}}}
	normalize("dynamodb", "BatchGetItem", responses)
	assert.Equal(t, map[string]any{"Responses": map[string]any{"t": []any{
		map[string]any{"k": map[string]any{"S": "a"}}, map[string]any{"k": map[string]any{"S": "b"}},
	}}}, responses)

	throughput := func(v any) map[string]any {
		return map[string]any{"LastIncreaseDateTime": v, "ReadCapacityUnits": 0.0}
	}
	wire := map[string]any{table: map[string]any{"CreationDateTime": 1.7e9, "ProvisionedThroughput": throughput(0.0)}}
	assert.Equal(t, map[string]any{table: map[string]any{
		"CreationDateTime": normalized, "ProvisionedThroughput": throughput(normalized),
	}}, normalize("dynamodb", "DescribeTable", wire), "a wire body's timestamps are numbers")
}

func Test_matchPath(t *testing.T) {
	const (
		tableID    = "Table.TableId"
		timestamps = "Table.**.*DateTime"
	)

	tests := []struct {
		pattern string
		path    string
		want    bool
	}{
		{tableID, tableID, true},
		{tableID, "Item.Table.TableId", false},
		{tableID, "Table", false},
		{timestamps, "Table.CreationDateTime", true},
		{timestamps, "Table.GlobalSecondaryIndexes.ProvisionedThroughput.LastIncreaseDateTime", true},
		{timestamps, "TableDescription.CreationDateTime", false},
		{"Responses.*", "Responses.t", true},
		{"Responses.*", "Responses.t.k", false},
	}

	for _, tt := range tests {
		t.Run(tt.pattern+" "+tt.path, func(t *testing.T) {
			assert.Equal(t, tt.want, matchPath(strings.Split(tt.pattern, "."), strings.Split(tt.path, ".")))
		})
	}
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
