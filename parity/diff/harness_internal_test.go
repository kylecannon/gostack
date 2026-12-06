package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"hash/crc32"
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
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/kylecannon/gostack/codegen/spec"
	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// plantedMessage is the error message the planted server rewrites.
	plantedMessage = "The conditional request failed"
	// crcHeader is the body checksum a rewritten body no longer matches.
	crcHeader = "X-Amz-Crc32"
	json10    = "application/x-amz-json-1.0"
	// badJSON is a JSON body cut short.
	badJSON = `{"b":1,`
)

// plant rewrites plantedMessage in every response body, the scratch build the
// harness must catch.
func plant(next http.Handler) http.Handler { return plantMessage(plantedMessage)(next) }

// plantMessage rewrites one error message in every response body, JSON or
// XML. The SDK checks X-Amz-Crc32 against a JSON body, so the plant sends the
// checksum of the body it rewrote, as a server with that message would;
// Test_wire covers the header.
func plantMessage(msg string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler { return planted(next, msg) }
}

func planted(next http.Handler, msg string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)

		body := bytes.ReplaceAll(rec.Body.Bytes(), []byte(msg), []byte(msg+" (planted)"))
		maps.Copy(w.Header(), rec.Header())

		if rec.Header().Get(crcHeader) != "" {
			w.Header().Set(crcHeader, strconv.FormatUint(uint64(crc32.ChecksumIEEE(body)), 10))
		}

		w.Header().Del("Content-Length")
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	})
}

// runAgainst runs the harness on two endpoints with the given case filter and
// generated count, and returns the verdict.
func runAgainst(t *testing.T, svc, a, b, filter string, generated int) *verdict {
	t.Helper()

	opts := testOptions(t, svc, a, b, filter, generated)

	v, err := execute(t.Context(), opts, io.Discard, io.Discard)
	require.NoError(t, err)

	report, err := os.ReadFile(filepath.Join(opts.outDir, "report.md"))
	require.NoError(t, err)
	assert.Contains(t, string(report), "# Differential parity report")

	return v
}

func testOptions(t *testing.T, svc, a, b, filter string, generated int) *options {
	t.Helper()

	return &options{
		services: []string{svc}, aEndpoint: a, bEndpoint: b, workers: 4,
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
	for _, svc := range registered() {
		t.Run("two servers of one build differ nowhere in "+svc, func(t *testing.T) {
			v := runAgainst(t, svc, newServer(t, nil), newServer(t, nil), "", 40)

			for _, d := range v.New {
				t.Errorf("%s %s: %v", d.ID, d.Op, d.Paths)
			}

			assert.Empty(t, v.Stale)
			assert.Positive(t, v.succeeded[svc], "a corpus whose every call failed compares nothing but failures")
		})
	}

	t.Run("SNS that cannot deliver to SQS on both sides stops the run", func(t *testing.T) {
		// The services are bound to a handler that answers every call they make
		// to each other with a 500: no delivery reaches a queue on either side,
		// and two empty queues would otherwise compare equal.
		broken := func() string {
			return serve(t, nil, func(*gateway.Gateway) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				})
			})
		}
		opts := testOptions(t, serviceSNS, broken(), broken(), "^sns/deliver/envelope$", 0)

		_, err := execute(t.Context(), opts, io.Discard, io.Discard)
		unmet, ok := errors.AsType[*unmetError](err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, envelopeDrainAt, unmet.calls, "the delivery read is the setup that stopped the run")
	})

	t.Run("SNS that loses part of a delivery on both sides stops the run", func(t *testing.T) {
		// Each side answers a 500 to every SQS send that holds the batch entry
		// "a": two or three of the four messages reach the queue on both
		// sides, which compare equal unless the drain's count is the check.
		lossy := func() string {
			return serve(t, nil, func(gw *gateway.Gateway) http.Handler {
				return dropping(inproc.NewHub(gw.InternalHandler()), `\"Message\": \"a\"`)
			})
		}
		opts := testOptions(t, serviceSNS, lossy(), lossy(), "^sns/deliver/envelope$", 0)

		_, err := execute(t.Context(), opts, io.Discard, io.Discard)
		unmet, ok := errors.AsType[*unmetError](err)
		require.True(t, ok, "%v", err)
		assert.Equal(t, envelopeDrainAt, unmet.calls)
	})

	t.Run("a FIFO group delivered out of order is found", func(t *testing.T) {
		v := runAgainst(t, serviceSNS, newServer(t, nil), newServer(t, swapping), "^sns/deliver/fifo$", 0)

		require.Len(t, v.New, 1, "the order the queue holds differs, and nothing else")
		assert.Equal(t, opFact, v.New[0].Op)
		assert.Equal(t, []string{
			".Output[2].Attributes.MessageDeduplicationId", ".Output[2].Body",
			".Output[3].Attributes.MessageDeduplicationId", ".Output[3].Body",
		}, v.New[0].Paths, "a3 and a4 change places in g1")
	})

	t.Run("a planted message in an XML body is found", func(t *testing.T) {
		const msg = "Topic does not exist"

		v := runAgainst(t, serviceSNS, newServer(t, nil), newServer(t, plantMessage(msg)), "sns/publish/standard", 0)

		require.NotEmpty(t, v.New)

		for _, d := range v.New {
			require.NotNil(t, d.B.Error, d.ID)
			assert.Contains(t, compact(d.B.Error), "(planted)", d.ID)
			assert.Equal(t, []string{".Error.Message", wireMessageXML}, d.Paths, d.ID)
		}
	})

	t.Run("a planted message is found", func(t *testing.T) {
		v := runAgainst(t, serviceDynamoDB, newServer(t, nil), newServer(t, plant),
			"transact|legacy/expected|gen/condition", 40)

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

	t.Run("a KMS key id differs once its rule is dropped", func(t *testing.T) {
		saved := kmsRules.fields
		t.Cleanup(func() { kmsRules.fields = saved })

		kmsRules.fields = slices.DeleteFunc(slices.Clone(saved), func(r rule) bool { return slices.Contains(r.paths, "**") })
		v := runAgainst(t, serviceKMS, newServer(t, nil), newServer(t, nil), "kms/key/describe", 0)

		require.NotEmpty(t, v.New)
		assert.True(t, slices.ContainsFunc(v.New, func(d *Difference) bool {
			return d.Op == opCreateKey && slices.Contains(d.Paths, ".Output.KeyMetadata.KeyId")
		}), "two servers' key ids are told apart")
	})

	t.Run("two dead servers are a run error, not a match", func(t *testing.T) {
		opts := testOptions(t, serviceDynamoDB, newServer(t, dead), newServer(t, dead), "legacy/expected", 0)

		_, err := execute(t.Context(), opts, io.Discard, io.Discard)
		require.ErrorIs(t, err, errNoAnswer)
	})

	t.Run("a filter that selects nothing is an error", func(t *testing.T) {
		opts := testOptions(t, serviceDynamoDB, "http://127.0.0.1:1", "http://127.0.0.1:1", "no such case", 0)

		_, err := execute(t.Context(), opts, io.Discard, io.Discard)
		require.ErrorIs(t, err, errNoCases)
	})

	t.Run("a run that stops reports the services that finished before it", func(t *testing.T) {
		opts := testOptions(t, serviceSNS, newServer(t, nil), newServer(t, deadKMS),
			"^sns/publish/standard$|^kms/key/describe$", 0)
		opts.services = []string{serviceSNS, serviceKMS}

		_, err := execute(t.Context(), opts, io.Discard, io.Discard)
		require.ErrorIs(t, err, errNoAnswer)

		report, err := os.ReadFile(filepath.Join(opts.outDir, "report.md"))
		require.NoError(t, err)
		assert.Contains(t, string(report), "this report holds the services that finished before it: sns\n")
		assert.FileExists(t, filepath.Join(opts.outDir, "differences.json"))
	})
}

// envelopeDrainAt is the number of calls sns/deliver/envelope makes before
// it reads the queue: CreateTopic, CreateQueue, Subscribe, two Publish and a
// PublishBatch.
const envelopeDrainAt = 6

// dropping answers a 500 to each SQS call whose body holds text, and passes
// every other call to next: a delivery that loses the messages holding text,
// however often SNS sends them again.
func dropping(next http.Handler, text string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		if strings.HasPrefix(r.Header.Get("X-Amz-Target"), "AmazonSQS.") && bytes.Contains(body, []byte(text)) {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}

		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

// swapping exchanges, in sns/deliver/fifo, the Publish of a3 with the
// PublishBatch entry a4 that follows it in group g1, message and
// deduplication id together, so the topic takes the same messages in another
// order: the queue holds what the other side's holds, with g1 out of order.
// Neither message repeats a deduplication id, so every answer stays the same.
func swapping(next http.Handler) http.Handler {
	swap := map[string]string{"a3": "a4", "a4": "a3", "d5": "d7", "d7": "d5"}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
			next.ServeHTTP(w, r)

			return
		}

		err := r.ParseForm()
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)

			return
		}

		if action := r.PostForm.Get("Action"); action == "Publish" || action == "PublishBatch" {
			for _, values := range r.PostForm {
				for i, v := range values {
					if to, ok := swap[v]; ok {
						values[i] = to
					}
				}
			}
		}

		body := r.PostForm.Encode()
		r.Body, r.ContentLength = io.NopCloser(strings.NewReader(body)), int64(len(body))
		r.Header.Set("Content-Length", strconv.Itoa(len(body)))
		r.Form, r.PostForm = nil, nil
		next.ServeHTTP(w, r)
	})
}

// deadKMS answers every call but KMS's, and ListKeys, so the KMS warm-up
// passes, and closes the connection on every other KMS call: a server whose
// KMS died after it started.
func deadKMS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Amz-Target")
		if !strings.HasPrefix(target, "TrentService.") || target == "TrentService.ListKeys" {
			next.ServeHTTP(w, r)

			return
		}

		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	})
}

// Test_buildCorpora checks that a corpus the case filter empties is left out,
// so a replay of one DynamoDB case warms no other service.
func Test_buildCorpora(t *testing.T) {
	opts := testOptions(t, serviceDynamoDB, "", "", "gen/update", 1)
	opts.services = registered()
	opts.corpus.seed = 42

	corpora, err := buildCorpora(opts)
	require.NoError(t, err)
	require.Len(t, corpora, 1)
	assert.Equal(t, serviceDynamoDB, corpora[0].service)
}

// Test_warmNeeds checks that a run warms the services its corpus needs: an
// SNS run reaches SQS with ListQueues, and a KMS run, which needs nothing,
// never reaches SQS.
func Test_warmNeeds(t *testing.T) {
	sqsCalls := func(svc, filter string) []string {
		var (
			mu    sync.Mutex
			calls []string
		)

		record := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if target := r.Header.Get("X-Amz-Target"); strings.HasPrefix(target, "AmazonSQS.") {
					mu.Lock()
					calls = append(calls, target)
					mu.Unlock()
				}

				next.ServeHTTP(w, r)
			})
		}

		opts := testOptions(t, svc, newServer(t, record), newServer(t, nil), filter, 0)
		_, err := execute(t.Context(), opts, io.Discard, io.Discard)
		require.NoError(t, err)

		return calls
	}

	sns := sqsCalls(serviceSNS, "^sns/publish/standard$")
	require.NotEmpty(t, sns)
	assert.Equal(t, "AmazonSQS.ListQueues", sns[0], "the SNS run warms SQS before its cases")
	assert.Empty(t, sqsCalls(serviceKMS, "^kms/key/describe$"))
}

// Test_runCaseFacts checks that a fact is counted apart from calls: a case of
// facts alone makes no call and no succeeded one.
func Test_runCaseFacts(t *testing.T) {
	r := &runner{
		a: &side{label: "a"}, b: &side{label: "b"}, service: serviceKMS, progress: io.Discard,
		fail: func(err error) { t.Fatal(err) },
	}
	r.runCase(t.Context(), &Case{Name: "facts", Body: func(_ context.Context, s *Session) { s.fact("f", "v") }})

	assert.Equal(t, int64(1), r.facts.Load())
	assert.Zero(t, r.calls.Load())
	assert.Zero(t, r.succeeded.Load())
}

// Test_reportRules checks the report's normalized values section: every rule
// names its paths, a result rule its members and their XML wire paths, and
// only the services whose rules the run applied are listed.
func Test_reportRules(t *testing.T) {
	section := func(applied ...string) string {
		var b strings.Builder

		require.NoError(t, writeReport(&b, runInfo{Services: registered(), Applied: applied}, &verdict{}))
		s, _, _ := strings.Cut(strings.SplitN(b.String(), "## Normalized values\n", 2)[1], "\n## ")

		return s
	}

	all := slices.Sorted(maps.Keys(services))
	every := section(all...)
	assert.NotContains(t, every, "``", "a rule printed with no path")
	assert.Contains(t, every, "- sns `MessageId`, `PublishResponse.PublishResult.MessageId` (Publish): ")

	for _, svc := range all {
		assert.Equal(t, len(rulesOf(svc).fields), strings.Count(every, "\n- "+svc+" `"), svc)
	}

	kms := section(serviceKMS)
	assert.Contains(t, kms, "\n- "+serviceKMS+" `")
	assert.NotContains(t, kms, "\n- "+serviceSQS+" ", "a run that made no SQS call lists no SQS rule")
}

// Test_applied checks that a run lists the rules of the services its cases
// reached: an SNS delivery case's SQS calls, and no service it did not call.
func Test_applied(t *testing.T) {
	opts := testOptions(t, serviceKMS, newServer(t, nil), newServer(t, nil), "^kms/key/describe$", 0)
	_, err := execute(t.Context(), opts, io.Discard, io.Discard)
	require.NoError(t, err)

	report, err := os.ReadFile(filepath.Join(opts.outDir, "report.md"))
	require.NoError(t, err)
	assert.NotContains(t, string(report), "\n- "+serviceSQS+" ")
	assert.Contains(t, string(report), "\n- "+serviceKMS+" `")

	opts = testOptions(t, serviceSNS, newServer(t, nil), newServer(t, nil), "^sns/deliver/raw$", 0)
	_, err = execute(t.Context(), opts, io.Discard, io.Discard)
	require.NoError(t, err)

	report, err = os.ReadFile(filepath.Join(opts.outDir, "report.md"))
	require.NoError(t, err)
	assert.Contains(t, string(report), "\n- "+serviceSQS+" `")
	assert.NotContains(t, string(report), "\n- "+serviceKMS+" ")
}

// Test_wire checks the wire comparison: a member the SDK does not decode is
// compared, the checksum and request id are compared for presence only, and
// numbers compare as values.
func Test_wire(t *testing.T) {
	s := newSession(&side{label: "a"}, serviceDynamoDB)
	answer := func(header http.Header, body string) any {
		w := s.wire(serviceDynamoDB, "GetItem", &capture{status: http.StatusOK, header: header, body: []byte(body)}, nil)

		return toTree(Answer{Wire: w})
	}
	headers := func(crc, id string) http.Header {
		h := http.Header{"Content-Type": {json10}, "X-Amzn-Requestid": {id}}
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

// lateCheck answers each request at once, having read only ContentLength
// bytes of its body, and keeps the body: the transport's check that nothing
// follows the body can run after the answer arrived, and the test runs it
// then.
type lateCheck struct{ body io.ReadCloser }

func (l *lateCheck) RoundTrip(req *http.Request) (*http.Response, error) {
	_, err := io.Copy(io.Discard, io.LimitReader(req.Body, req.ContentLength))
	if err != nil {
		return nil, fmt.Errorf("read request body: %w", err)
	}

	l.body = req.Body

	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}")), Request: req,
	}, nil
}

// Test_capturingRequestBody checks that the request body capturing sends
// still finds its end after the SDK closed it, which it does once the answer
// arrives. One whose WriteTo answers io.EOF fails the transport's late check,
// and the transport then closes the connection an answer is being read from.
func Test_capturingRequestBody(t *testing.T) {
	late := &lateCheck{}
	c := sqs.NewFromConfig(aws.Config{
		Region: region, Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
		BaseEndpoint: aws.String("http://127.0.0.1:1"), RetryMaxAttempts: 1,
		HTTPClient: &http.Client{Transport: capturing{next: late}},
	})

	_, err := c.ReceiveMessage(t.Context(), &sqs.ReceiveMessageInput{QueueUrl: aws.String("http://127.0.0.1:1/q")})
	require.NoError(t, err)
	require.NotNil(t, late.body)

	_, err = io.Copy(io.Discard, late.body)
	assert.NoError(t, err, "the body the SDK closed reads as ended")
}

func Test_setupFailure(t *testing.T) {
	failed := Call{Op: "CreateTable", Phase: phaseSetup, Answer: Answer{Error: &APIError{Code: "X"}}}
	ok := Call{Op: "CreateTable", Phase: phaseSetup}
	body := Call{Op: "PutItem", Phase: phaseBody, Answer: Answer{Error: &APIError{Code: "X"}}}

	calls := func(cs ...Call) *Session { return &Session{calls: cs} }
	unmet := func(n ...int) *Session { return &Session{calls: []Call{ok}, unmet: n} }

	c := &Case{Name: "c"}
	require.Error(t, setupFailure(c, calls(failed), calls(failed)), "both sides failed setup")
	require.NoError(t, setupFailure(c, calls(failed), calls(ok)), "one side: a difference, not a run error")
	require.NoError(t, setupFailure(c, calls(ok, body), calls(ok, body)), "a body error is an answer")
	require.NoError(t, setupFailure(&Case{Name: "c", SetupMayFail: true}, calls(failed), calls(failed)))
	require.Error(t, setupFailure(c, unmet(1), unmet(1)), "both setups answered no ARN")
	require.NoError(t, setupFailure(c, unmet(1), unmet()), "one side answered no ARN: a difference")
	require.NoError(t, setupFailure(c, unmet(1), unmet(2)), "different setups")

	t.Run("a setup that answers nothing is unmet", func(t *testing.T) {
		s := newSession(&side{label: "a"}, serviceSNS)
		assert.Equal(t, "arn", s.setup(func() string { return "arn" }))
		assert.Empty(t, s.unmet)
		assert.Empty(t, s.setup(func() string { s.calls = append(s.calls, ok); return "" }))
		assert.Equal(t, []int{1}, s.unmet)
		assert.Equal(t, phaseSetup, s.phase, "the phase is put back")
	})
}

func Test_generators(t *testing.T) {
	url := newServer(t, nil)
	sd := newSide("a", url)

	_, err := sd.ddb().ListTables(t.Context(), nil)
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
		caseA = "x/a"
		idA   = caseA + "#1"
		idE   = "x/e#1"
		idF   = "x/f#1"
		pin   = "ok 0123456789ab"
		op    = "PutItem"
		pin2  = "ValidationException ba9876543210"
		crash = "InternalError 555555555555"
	)

	body := []string{".Output.Count"}
	diffs := []Difference{
		{ID: idA, Case: caseA, Op: op, PinA: pin, PinB: crash, Paths: body},
		{ID: "x/b#2", Case: "x/b", Op: op, PinA: pin, PinB: crash, Paths: body},
		{ID: idE, Case: "x/e", Op: op, PinA: pin2, PinB: crash, Paths: body},
		{ID: idF, Case: "x/f", Op: op, PinA: pin, PinB: pin2, Paths: body},
	}
	known := map[string]*Known{
		idA:     {ID: idA, Op: op, A: pin, B: crash, Reason: reasonUnbuilt},
		"x/c#1": {ID: "x/c#1", Op: op, A: pin, B: crash, Reason: reasonUnbuilt},
		"x/d#1": {ID: "x/d#1", Op: op, A: pin, B: crash, Reason: reasonUnbuilt},
		idE:     {ID: idE, Op: op, A: pin, B: crash, Reason: reasonLocalStackCrash},
		idF:     {ID: idF, Op: op, A: pin, B: crash, Reason: reasonLocalStackCrash},
	}

	ran := map[string]bool{caseA: true, "x/b": true, "x/c": true, "x/e": true, "x/f": true}
	v := judge(diffs, &knownList{calls: known}, ran)

	require.Len(t, v.New, 3)
	assert.Equal(t, "x/b#2", v.New[0].ID)
	assert.Equal(t, idE, v.New[1].ID, "side a's answer changed, so the entry does not cover it")
	assert.Equal(t, known[idE], v.New[1].Mismatch)
	assert.Equal(t, idF, v.New[2].ID, "side b's answer changed, so the entry does not cover it")
	assert.Equal(t, known[idF], v.New[2].Mismatch)
	require.Len(t, v.Known, 1)
	assert.Equal(t, reasonUnbuilt, v.Known[0].Known.Reason)
	require.Len(t, v.Stale, 3, "x/d did not run, so its entry is not stale")

	slices.SortFunc(v.Stale, func(a, b *staleEntry) int { return strings.Compare(a.ID, b.ID) })
	assert.Equal(t, "x/c#1", v.Stale[0].ID)
	assert.Equal(t, "no longer differs", v.Stale[0].Why)
	assert.Equal(t, idE, v.Stale[1].ID)
	assert.Contains(t, v.Stale[1].Why, pin2)
	assert.Equal(t, idF, v.Stale[2].ID)
	assert.Contains(t, v.Stale[2].Why, "b \""+pin2)
	assert.True(t, v.failed())
	assert.False(t, (&verdict{Known: v.Known}).failed())
}

func Test_judgeShared(t *testing.T) {
	const (
		ct    = "Content-Type"
		flaky = "attribute_type, operand type: {"
	)

	known, err := parseKnown("x", []byte("- header: "+crcHeader+"\n  a: absent\n  b: <normalized>\n  reason: unbuilt\n"+
		"- header: "+ct+"\n  a: "+json10+"\n  b: application/json\n  reason: aws-documented\n  document: d\n"+
		"- pattern: 'operand type: \\{(.*)\\}$'\n  cases: x/gen/\n  reason: localstack-flaky\n"+
		"- pattern: 'never (x)'\n  cases: x/gen/\n  reason: localstack-flaky\n"))
	require.NoError(t, err)

	list := &knownList{calls: map[string]*Known{}, shared: known}
	answer := func(contentType, crc, msg string) *Answer {
		w := &wireAnswer{Headers: map[string]any{ct: contentType}}
		if crc != "" {
			w.Headers[crcHeader] = crc
		}

		return &Answer{Error: &APIError{Code: "ValidationException", Message: msg}, Wire: w}
	}
	diff := func(id string, a, b *Answer) Difference {
		name, _, _ := strings.Cut(id, "#")
		d := Difference{ID: id, Case: name, Op: "Scan", A: a, B: b}
		d.Paths = diffPaths(toTree(*a), toTree(*b), "", nil)

		return d
	}
	ls := func(msg string) *Answer { return answer("application/json", normalized, msg) }
	// onWire adds the message the body carried, which may differ from the
	// decoded one.
	onWire := func(a *Answer, msg string) *Answer {
		a.Wire.Body = map[string]any{"__type": "x#ValidationException", "message": msg}

		return a
	}

	diffs := func() []Difference {
		return []Difference{
			diff("x/a#1", answer(json10, "", "m"), ls("m")),
			diff("x/a#2", answer(json10, "", "m"), ls("other")),
			diff("x/gen/1#1", answer(json10, "", flaky+"A,B,C}"), ls(flaky+"C,A,B}")),
			diff("x/gen/2#1", answer(json10, "", flaky+"A,B}"), ls(flaky+"A,B,C}")),
			diff("x/gen/3#1", answer("text/plain", "", "m"), ls("m")),
			diff("x/gen/4#1", onWire(answer(json10, "", flaky+"A,B}"), flaky+"A,B}"),
				onWire(ls(flaky+"B,A}"), flaky+"B}")),
			diff("x/gen/5#1", onWire(answer(json10, "", flaky+"A,B}"), flaky+"A,B}"),
				onWire(ls(flaky+"B,A}"), flaky+"B,A}")),
			diff("y/a#1", answer(json10, "", "m"), ls("m")),
		}
	}

	ran := map[string]bool{"x/a": true, "x/gen/1": true}
	v := judge(diffs(), list, ran)

	ids := func(ds []*Difference) []string {
		out := make([]string, len(ds))
		for i, d := range ds {
			out[i] = d.ID
		}

		return out
	}

	assert.Equal(t, []string{"x/a#1", "x/gen/1#1", "x/gen/5#1"}, ids(v.Known),
		"both headers covered; members reordered, decoded and on the wire")
	assert.Equal(t, []string{"x/a#2", "x/gen/2#1", "x/gen/3#1", "x/gen/4#1", "y/a#1"}, ids(v.New))
	assert.Equal(t, []string{errorMessage}, v.New[0].Paths,
		"a header entry covers its header only; the message is still new")
	assert.Len(t, v.New[0].Covered, 2)
	assert.Equal(t, []string{errorMessage}, v.New[1].Paths, "a missing member is not a reordering")
	assert.Contains(t, v.New[2].Paths, ".Wire.Headers."+ct, "another Content-Type is not the pinned one")
	assert.Equal(t, []string{errorMessage, wireMessage}, v.New[3].Paths,
		"a wire message missing a member is not covered by a reordered decoded one")
	assert.Len(t, v.New[4].Paths, 2, "another service's calls are not covered")
	require.Len(t, v.Stale, 1, "the pattern that matched nothing is stale; both headers and the other pattern hit")
	assert.Equal(t, "never (x)", v.Stale[0].Pattern)
	assert.Empty(t, v.Idle)

	// A run over part of the corpus does not judge header and pattern
	// entries: the one that covered nothing is idle, and the run passes on it.
	only := []Difference{diffs()[0]}
	v = judge(only, list, ran)
	v.partial()
	assert.Empty(t, v.Stale)
	require.Len(t, v.Idle, 2, "the attribute_type pattern and the never pattern covered nothing")
	assert.False(t, v.failed())

	v = judge([]Difference{diffs()[0]}, list, ran)
	assert.Len(t, v.Stale, 2, "the same run over the whole corpus judges them stale")
}

// Test_unverifiedBothRefuse checks that reason localstack-unverified lists
// one call both sides refuse, pinned to each side's whole refusal: any other
// entry form with that reason, and a call entry whose pin is not an error
// code and hash, is refused at load; and a pinned entry stops covering the
// call once either side's refusal changes.
func Test_unverifiedBothRefuse(t *testing.T) {
	const (
		note     = "  reason: localstack-unverified\n  note: probe\n"
		callCase = "x/a"
		callID   = callCase + "#1"
	)

	call := func(a, b string) string {
		return "- id: " + callID + "\n  op: Scan\n  a: " + a + "\n  b: " + b + "\n" + note
	}
	codes := "  a: ValidationException\n  b: ValidationException\n"

	for name, give := range map[string]string{
		"a answers":         call("ok 000000000000", "ValidationException 000000000000"),
		"b answers":         call("ValidationException 000000000000", "ok 000000000000"),
		"b bare ok":         call("ValidationException 000000000000", "ok"),
		"b none":            call("ValidationException 000000000000", "none"),
		"a empty code":      call("' 000000000000'", "ValidationException 000000000000"),
		"b code, no hash":   call("ValidationException 000000000000", "ValidationException"),
		"pattern form":      "- pattern: 'p'\n  cases: x/gen/\n  op: Scan\n" + codes + note,
		"pattern, no codes": "- pattern: '(p)'\n  cases: x/gen/\n" + note,
		"header entry":      "- header: X-H\n  a: '1'\n  b: '2'\n" + note,
		"member entry":      "- member: Output.X\n  op: Scan\n  a: absent\n  b: present\n" + note,
		"member error code": "- member: Error.Code\n  op: Scan\n  a: ValidationException\n  b: InternalFailure\n" + note,
	} {
		_, err := parseKnown("x", []byte(give))
		require.ErrorIs(t, err, errKnownEntry, name)
	}

	refuse := func(code, msg string) *Answer { return &Answer{Error: &APIError{Code: code, Message: msg}} }
	a, b := refuse("ValidationException", "first"), refuse("ValidationException", "second")

	known, err := parseKnown("x", []byte(call(pinOf(a), pinOf(b))))
	require.NoError(t, err)

	list := &knownList{calls: map[string]*Known{known[0].ID: known[0]}}
	diff := func(a, b *Answer) Difference {
		d := Difference{ID: callID, Case: callCase, Op: "Scan", A: a, B: b, PinA: pinOf(a), PinB: pinOf(b)}
		d.Paths = diffPaths(toTree(*a), toTree(*b), "", nil)

		return d
	}
	ran := map[string]bool{callCase: true}

	v := judge([]Difference{diff(a, b)}, list, ran)
	require.Len(t, v.Known, 1, "both pinned refusals")
	assert.Empty(t, v.Stale)

	v = judge([]Difference{diff(refuse("ValidationException", "another"), b)}, list, ran)
	assert.Len(t, v.New, 1, "gostack names another refusal: a new difference")
	assert.Len(t, v.Stale, 1, "and the entry pinned to the old one is stale")
}

// Test_judgeMember checks a member entry: it covers its member decoded and on
// the wire, below it too, only for its operation and only where both sides
// hold the pinned values; anything else on the call stays new; and a call
// with more differing paths than the list shows is never known.
func Test_judgeMember(t *testing.T) {
	const entry = "- member: %s\n  op: %s\n  a: %s\n  b: %s\n  reason: aws-documented\n  document: d\n"

	var yaml strings.Builder

	_, _ = fmt.Fprintf(&yaml, entry, "Output.CC", "DeleteItem", absent, present)
	_, _ = fmt.Fprintf(&yaml, entry, "Error.Code", "ExecuteStatement", "DupException", "Dup")
	_, _ = fmt.Fprintf(&yaml, entry, "Output.T.Stamp", "CreateTable", absent, present)
	_, _ = fmt.Fprintf(&yaml, entry, "Output.L.ARN", "ListTables", present, absent)

	// Twelve members of UpdateTable that only b sends, each with its entry,
	// fill the listed paths; a thirteenth difference, uncovered, is cut.
	wideA, wideB := map[string]any{"Z": "1"}, map[string]any{"Z": "2"}
	for i := range maxPaths {
		name := fmt.Sprintf("M%02d", i)
		wideB[name] = "x"
		_, _ = fmt.Fprintf(&yaml, entry, "Output."+name, "UpdateTable", absent, present)
	}

	known, err := parseKnown("x", []byte(yaml.String()))
	require.NoError(t, err)

	list := &knownList{calls: map[string]*Known{}, shared: known}
	out := func(body map[string]any) *Answer {
		return &Answer{Output: body, Wire: &wireAnswer{Status: 200, Body: body}}
	}
	fail := func(code string) *Answer {
		return &Answer{
			Error: &APIError{Code: code, Message: "m"},
			Wire:  &wireAnswer{Status: 400, Body: map[string]any{"__type": code, "message": "m"}},
		}
	}
	diff := func(id, op string, a, b *Answer) Difference {
		name, _, _ := strings.Cut(id, "#")
		d := Difference{ID: id, Case: name, Op: op, A: a, B: b}
		d.Paths = capPaths(diffPaths(toTree(*a), toTree(*b), "", nil))

		return d
	}
	cc := map[string]any{"CapacityUnits": 1.0}

	diffs := func() []Difference {
		return []Difference{
			diff("x/del#1", "DeleteItem", out(map[string]any{}), out(map[string]any{"CC": cc})),
			diff("x/del#2", "DeleteItem", out(map[string]any{"N": "1"}), out(map[string]any{"CC": cc, "N": "2"})),
			diff("x/del#3", "PutItem", out(map[string]any{}), out(map[string]any{"CC": cc})),
			diff("x/del#4", "DeleteItem", out(map[string]any{"CC": cc}), out(map[string]any{"CC": map[string]any{}})),
			diff("x/dup#1", "ExecuteStatement", fail("DupException"), fail("Dup")),
			diff("x/dup#2", "ExecuteStatement", fail("DupException"), fail("Other")),
			diff("x/tab#1", "CreateTable", out(map[string]any{"T": map[string]any{}}),
				out(map[string]any{"T": map[string]any{"Stamp": 1.0}})),
			diff("x/tab#2", "UpdateTable", out(wideA), out(wideB)),
			diff("x/lst#1", "ListTables", out(map[string]any{"L": []any{entryWith("1", "a1"), entryWith("2", "a2")}}),
				out(map[string]any{"L": []any{entryWith("1", ""), entryWith("2", "")}})),
			diff("x/lst#2", "ListTables", out(map[string]any{"L": []any{entryWith("1", "a1")}}),
				out(map[string]any{"L": []any{entryWith("2", "")}})),
			diff("x/lst#3", "ListTables", out(map[string]any{"L": []any{entryWith("1", "")}}),
				out(map[string]any{"L": []any{entryWith("1", "b1")}})),
		}
	}

	ran := map[string]bool{"x/del": true, "x/dup": true, "x/tab": true, "x/lst": true}
	v := judge(diffs(), list, ran)

	ids := func(ds []*Difference) []string {
		out := make([]string, len(ds))
		for i, d := range ds {
			out[i] = d.ID
		}

		return out
	}

	assert.Equal(t, []string{"x/del#1", "x/dup#1", "x/tab#1", "x/lst#1"}, ids(v.Known),
		"a member, decoded and on the wire; an error code and __type; a nested member; a member in each element")
	assert.Equal(t, []string{"x/del#2", "x/del#3", "x/del#4", "x/dup#2", "x/tab#2", "x/lst#2", "x/lst#3"}, ids(v.New))
	assert.Equal(t, []string{".Output.L[0].N", ".Wire.Body.L[0].N"}, v.New[5].Paths,
		"the member in each element is covered, and the element's other members are not")
	assert.Len(t, v.New[6].Paths, 2, "an element whose sides hold other than the pins is not covered")
	assert.Equal(t, []string{".Output.N", ".Wire.Body.N"}, v.New[0].Paths, "the member entry covers its member only")
	assert.Len(t, v.New[1].Paths, 2, "another operation's member is not covered")
	assert.Contains(t, v.New[2].Paths, ".Output.CC.CapacityUnits: only a has it", "a sent it, against the pin absent")
	assert.Len(t, v.New[3].Paths, 2, "another code is not the pinned one")
	assert.Equal(t, []string{morePaths}, v.New[4].Paths,
		"covering every listed path leaves a call whose list was cut new")
	assert.Empty(t, v.Stale, "the UpdateTable entries covered their paths, though the call stays new")

	// A full run where an operation answers alike leaves its entry stale.
	v = judge(diffs()[4:5], list, ran)
	assert.Len(t, v.Stale, 3+maxPaths, "every entry but the error code's")
}

// entryWith is a list element with the name n and, when arn is not "", an ARN.
func entryWith(n, arn string) map[string]any {
	e := map[string]any{"N": n}
	if arn != "" {
		e["ARN"] = arn
	}

	return e
}

// Test_sortedBody checks what the server receives: the same seed sends the
// same bytes on two runs, with every object's members in name order, and
// gostack reads every request (the content length and signature follow the
// rewritten body).
func Test_sortedBody(t *testing.T) {
	var (
		mu     sync.Mutex
		bodies [][]byte
	)

	record := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)

			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()

			r.Body = io.NopCloser(bytes.NewReader(body))
			next.ServeHTTP(w, r)
		})
	}

	sd := newSide("a", newServer(t, record))
	c := services[serviceDynamoDB].build(corpusOptions{generated: 40, seedBase: 1})

	for _, cs := range c.first {
		newSession(sd, serviceDynamoDB).run(t.Context(), cs)
	}

	var update []*Case

	for _, cs := range c.all() {
		if strings.HasPrefix(cs.Name, "dynamodb/gen/update/") {
			update = append(update, cs)
		}
	}

	require.NotEmpty(t, update)

	run := func() [][]byte {
		mu.Lock()
		bodies = nil
		mu.Unlock()

		for _, cs := range update {
			s := newSession(sd, serviceDynamoDB)
			for _, call := range s.run(t.Context(), cs) {
				assert.NotEqual(t, "SerializationException", outcome(&call.Answer), cs.Name)
			}

			require.NoError(t, s.fatal, cs.Name)
		}

		mu.Lock()
		defer mu.Unlock()

		return slices.Clone(bodies)
	}

	first, second := run(), run()
	require.Equal(t, first, second, "a seed sends the same bytes on every run")

	for _, body := range first {
		v := jsontext.Value(bytes.Clone(body))
		require.NoError(t, v.Format(jsontext.ReorderRawObjects(true)))
		assert.Equal(t, string(v), string(body), "members in name order")
	}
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
	const (
		pins    = "  op: PutItem\n  a: ok 0123456789ab\n  b: InternalError 0123456789ab\n"
		refused = "  op: PutItem\n  a: ValidationException 0123456789ab\n  b: InternalError 0123456789ab\n"
		flaky   = "  cases: svc/gen/\n  reason: localstack-flaky\n"
	)

	tests := []struct {
		name    string
		give    string
		wantErr string
	}{
		{name: "every reason", give: "- id: a#1\n" + pins + "  reason: unbuilt\n- id: a#2\n" + pins +
			"  reason: localstack-crash\n- id: a#3\n" + pins +
			"  reason: aws-documented\n  document: https://docs.aws.amazon.com/x\n- id: a#4\n" + refused +
			"  reason: localstack-unverified\n  note: probe\n- id: a#5\n" + pins +
			"  reason: localstack-defect\n  note: names another index\n"},
		{
			name: "defect needs a note", give: "- id: a#1\n" + pins + "  reason: localstack-defect\n",
			wantErr: "needs a note naming the defect",
		},
		{
			name: "unverified needs a note", give: "- id: a#1\n" + pins + "  reason: localstack-unverified\n",
			wantErr: "needs a note",
		},
		{name: "empty file", give: ""},
		{name: "unknown reason", give: "- id: a#1\n" + pins + "  reason: flaky\n", wantErr: `reason "flaky"`},
		{
			name: "documented needs a document", give: "- id: a#1\n" + pins + "  reason: aws-documented\n",
			wantErr: "needs a document",
		},
		{name: "id names a call", give: "- id: a\n" + pins + "  reason: unbuilt\n", wantErr: "<case>#<call>"},
		{name: "unknown field", give: "- id: a#1\n" + pins + "  reason: unbuilt\n  why: x\n", wantErr: "why"},
		{name: "pinned", give: "- id: a#1\n  reason: unbuilt\n", wantErr: "op, a and b must pin"},
		{
			name: "b pinned", give: "- id: a#1\n  op: PutItem\n  a: ok 0123456789ab\n  reason: unbuilt\n",
			wantErr: "op, a and b must pin",
		},
		{name: "header", give: "- header: H\n  a: absent\n  b: x\n  reason: unbuilt\n"},
		{name: "header pins both", give: "- header: H\n  a: x\n  reason: unbuilt\n", wantErr: "a and b must pin"},
		{
			name: "header takes no op", give: "- header: H\n  a: x\n  b: y\n  op: PutItem\n  reason: unbuilt\n",
			wantErr: "no op",
		},
		{name: "pattern", give: "- pattern: 'k: \\{(.*)\\}'\n" + flaky},
		{name: "pattern group", give: "- pattern: 'k: .*'\n" + flaky, wantErr: "capture group"},
		{
			name: "pattern cases", give: "- pattern: '(x)'\n  cases: other/\n  reason: localstack-flaky\n",
			wantErr: "case prefix of svc",
		},
		{name: "flaky is a pattern", give: "- id: a#1\n" + pins + "  reason: localstack-flaky\n", wantErr: "pattern entry"},
		{name: "pattern is flaky", give: "- pattern: '(x)'\n  cases: svc/\n  reason: unbuilt\n", wantErr: "pattern entry"},
		{name: "one form", give: "- id: a#1\n  header: H\n" + pins + "  reason: unbuilt\n", wantErr: "exactly one"},
		{name: "member", give: "- member: Output.X.Y\n  op: PutItem\n  a: absent\n  b: present\n  reason: unbuilt\n"},
		{name: "member code", give: "- member: Error.Code\n  op: PutItem\n  a: A\n  b: B\n  reason: unbuilt\n"},
		{
			name: "member root", give: "- member: Error.Message\n  op: PutItem\n  a: x\n  b: y\n  reason: unbuilt\n",
			wantErr: "Output.<path> or Error.Code",
		},
		{
			name: "member index", give: "- member: Output.L[0]\n  op: PutItem\n  a: x\n  b: y\n  reason: unbuilt\n",
			wantErr: "no index",
		},
		{
			name: "member op", give: "- member: Output.X\n  a: absent\n  b: present\n  reason: unbuilt\n",
			wantErr: "names the operation",
		},
		{
			name:    "member pins differ",
			give:    "- member: Output.X\n  op: PutItem\n  a: present\n  b: present\n  reason: unbuilt\n",
			wantErr: "same value",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseKnown("svc", []byte(tt.give))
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
	for svc, reg := range services {
		t.Run(svc, func(t *testing.T) {
			known, err := loadKnown("known", []string{svc})
			require.NoError(t, err)

			c := reg.build(corpusOptions{generated: defaultGenerated, seedBase: 1})
			if c == nil {
				t.Skip("no corpus")
			}

			byName := map[string]*Case{}

			for _, cs := range c.all() {
				byName[cs.Name] = cs
			}

			model := loadModel(t, svc)

			for _, k := range known.shared {
				switch {
				case k.Header != "":
					compared := slices.ContainsFunc(rulesOf(svc).headers, func(h header) bool { return h.name == k.Header })
					assert.True(t, compared, "%s: the header is not one the rules compare", k.name())
				case k.Member != "":
					require.NoError(t, checkMemberModel(model, k), k.name())
				default:
					assert.True(t, slices.ContainsFunc(slices.Collect(maps.Keys(byName)), func(n string) bool {
						return strings.HasPrefix(n, k.Cases)
					}), "%s: no case starts with %s", k.name(), k.Cases)
				}
			}

			if len(known.calls) == 0 {
				return
			}

			sd := newSide("a", newServer(t, nil))
			for _, cs := range c.first {
				_, err := replay(t.Context(), sd, svc, cs)
				require.NoError(t, err, cs.Name)
			}

			for _, id := range replayOrder(slices.Collect(maps.Keys(known.calls)), c.last) {
				k := known.calls[id]
				name, index, _ := strings.Cut(id, "#")
				cs, ok := byName[name]
				require.True(t, ok, "%s: no case %s", id, name)

				n, err := strconv.Atoi(index)
				require.NoError(t, err, id)

				calls, err := replay(t.Context(), sd, svc, cs)
				require.NoError(t, err, id)
				require.True(t, n >= 1 && n <= len(calls), "%s: the case makes %d calls", id, len(calls))
				assert.Equal(t, k.Op, calls[n-1].Op, id)
				assert.Equal(t, k.A, pinOf(&calls[n-1].Answer), id)
			}
		})
	}
}

// errReplayUnmet is a replayed case whose setup answered nothing the case
// needs.
var errReplayUnmet = errors.New("a setup answered nothing the case needs")

// replay runs cs on sd and answers its calls, with an error when they are not
// gostack's answers to the case: a call that got no answer (the session's
// fatal error) or a setup left unmet. A drain whose ReceiveMessage lost its
// connection returns what it read before, often nothing, and the fact made of
// it would otherwise be compared as gostack's answer.
func replay(ctx context.Context, sd *side, svc string, cs *Case) ([]Call, error) {
	s := newSession(sd, svc)
	calls := s.run(ctx, cs)

	if s.fatal != nil {
		return calls, s.fatal
	}

	if len(s.unmet) > 0 && !cs.SetupMayFail {
		return calls, fmt.Errorf("%w: the setup ending at call %d", errReplayUnmet, s.unmet[0])
	}

	return calls, nil
}

// Test_replayNoAnswer checks that replay reports a drain cut off by the
// transport, which leaves sns/gen/filter/seed=107's fact empty: the answer
// Test_committedKnown once compared and failed on, now and then in CI.
func Test_replayNoAnswer(t *testing.T) {
	cut := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Amz-Target") != "AmazonSQS.ReceiveMessage" {
				h.ServeHTTP(w, r)

				return
			}

			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		})
	}

	sd := newSide("a", newServer(t, cut))
	calls, err := replay(t.Context(), sd, serviceSNS, filterCase(107))
	require.ErrorIs(t, err, errNoAnswer)
	require.Len(t, calls, 16)
	assert.Equal(t, "ok 03b7f5aeab01", pinOf(&calls[13].Answer), "the fact of a drain that read nothing")

	_, err = replay(t.Context(), newSide("a", newServer(t, nil)), serviceSNS, filterCase(107))
	require.NoError(t, err)
}

// loadModel reads the botocore model of the service svc, as the generator
// does.
func loadModel(t *testing.T, svc string) *spec.Service {
	t.Helper()

	loader, err := spec.NewLoader(filepath.Join("..", "..", "specs"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = loader.Close() })

	model, err := loader.Botocore(svc)
	require.NoError(t, err)

	return model
}

// errNotModeled is a member entry that names what the model does not hold.
var errNotModeled = errors.New("not in the model")

// checkMemberModel checks a member entry against the service's model: its
// operation is one of the service's, its member a path of that operation's
// output, and a pinned value one the member can hold: an enum value, true or
// false for a boolean, an error the operation or the service models for
// Error.Code. absent and present hold for any member.
func checkMemberModel(model *spec.Service, k *Known) error {
	op, ok := model.Operations[k.Op]
	if !ok {
		return fmt.Errorf("%w: no operation %s", errNotModeled, k.Op)
	}

	pins := []string{k.A, k.B}

	if k.Member == errorCode {
		for _, pin := range pins[:1] {
			if pin == absent || pin == present || slices.ContainsFunc(op.Errors, func(r spec.Ref) bool {
				return r.Shape == pin
			}) {
				continue
			}

			if sh, ok := model.Shapes[pin]; !ok || !sh.Exception {
				return fmt.Errorf("%w: %s answers no error %s", errNotModeled, k.Op, pin)
			}
		}

		return nil
	}

	if op.Output == nil {
		return fmt.Errorf("%w: %s has no output", errNotModeled, k.Op)
	}

	shape := model.Shapes[op.Output.Shape]

	for name := range strings.SplitSeq(strings.TrimPrefix(k.Member, outputRoot), ".") {
		for shape != nil && shape.Type == spec.TypeList {
			shape = model.Shapes[shape.Member.Shape]
		}

		if shape == nil || shape.Type != spec.TypeStructure {
			return fmt.Errorf("%w: %s of %s is below no structure", errNotModeled, name, k.Op)
		}

		m, ok := shape.Members.Lookup(name)
		if !ok {
			return fmt.Errorf("%w: %s's output has no member %s", errNotModeled, k.Op, k.Member)
		}

		shape = model.Shapes[m.Ref.Shape]
	}

	// Side a is gostack, which answers what the model allows; side b may not.
	for _, pin := range pins[:1] {
		switch {
		case pin == absent, pin == present:
		case len(shape.Enum) > 0 && !slices.Contains(shape.Enum, pin):
			return fmt.Errorf("%w: %s is not a value of %s", errNotModeled, pin, k.Member)
		case shape.Type == spec.TypeBoolean && pin != "true" && pin != "false":
			return fmt.Errorf("%w: %s is not a boolean", errNotModeled, pin)
		case shape.Type == spec.TypeStructure, shape.Type == spec.TypeList, shape.Type == spec.TypeMap:
			return fmt.Errorf("%w: %s is a %s, pinned to %s", errNotModeled, k.Member, shape.Type, pin)
		default:
		}
	}

	return nil
}

// Test_checkMemberModel checks that a member entry naming an operation, a
// member or a value the model lacks is refused.
func Test_checkMemberModel(t *testing.T) {
	model := loadModel(t, serviceDynamoDB)
	entry := func(op, member, a string) *Known {
		return &Known{Op: op, Member: member, A: a, B: absent}
	}

	for _, k := range []*Known{
		entry("DeleteTable", "Output.TableDescription.TableStatus", "DELETING"),
		entry("DeleteTable", "Output.TableDescription.TableId", present),
		entry("ExecuteStatement", errorCode, "DuplicateItemException"),
		entry("Query", "Output.Items", absent),
	} {
		require.NoError(t, checkMemberModel(model, k), k.Op+" "+k.Member)
	}

	for _, k := range []*Known{
		entry("DeleteTabel", "Output.TableDescription.TableStatus", "DELETING"),
		entry("DeleteTable", "Output.TableDescription.TableStaus", "DELETING"),
		entry("DeleteTable", "Output.TableDescription.TableStatus", "GONE"),
		entry("DeleteTable", "Output.TableDescription", "x"),
		entry("ExecuteStatement", errorCode, "NoSuchException"),
	} {
		require.ErrorIs(t, checkMemberModel(model, k), errNotModeled, k.Op+" "+k.Member+" "+k.A)
	}
}

// replayOrder sorts the call entry ids, those of the corpus's last cases
// after the rest: the last cases tear the fixtures down, as runAll runs them.
func replayOrder(ids []string, last []*Case) []string {
	teardown := map[string]bool{}
	for _, cs := range last {
		teardown[cs.Name] = true
	}

	var before, after []string

	for _, id := range slices.Sorted(slices.Values(ids)) {
		name, _, _ := strings.Cut(id, "#")
		if teardown[name] {
			after = append(after, id)
		} else {
			before = append(before, id)
		}
	}

	return append(before, after...)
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

	item := toTree(map[string]any{itemKey: map[string]any{tableID: str("x"), memberNextToken: str("y")}})
	assert.Equal(t, item, normalize("dynamodb", "ExecuteStatement", toTree(map[string]any{
		itemKey: map[string]any{tableID: str("x"), memberNextToken: str("y")},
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

	// A wire body that sends a member as null is not one that leaves it out.
	null := Answer{Wire: &wireAnswer{Status: 200, Body: map[string]any{"Count": nil, "Items": []any{}}}}
	gone := Answer{Wire: &wireAnswer{Status: 200, Body: map[string]any{"Items": []any{}}}}
	assert.Equal(t, []string{".Wire.Body.Count: null on a, absent on b"}, diffPaths(toTree(null), toTree(gone), "", nil))
	assert.Equal(t, []string{".Wire.Body.Count: absent on a, null on b"}, diffPaths(toTree(gone), toTree(null), "", nil))
	assert.Empty(t, diffPaths(toTree(null), toTree(null), "", nil))
}

// Test_sortBody checks the request bodies the middleware rewrites: JSON by
// member name, a form by key, anything else as sent, and a JSON or form body
// that does not parse is an error rather than an unsorted body.
func Test_sortBody(t *testing.T) {
	tests := []struct {
		name, contentType, give, want, wantErr string
	}{
		{
			name: "json 1.0", contentType: json10, give: `{"b":1.50,"a":{"d":"x","c":[2,1]}}`,
			want: `{"a":{"c":[2,1],"d":"x"},"b":1.50}`,
		},
		{
			name: "json with charset", contentType: "application/json; charset=utf-8", give: `{"b":1,"a":2}`,
			want: `{"a":2,"b":1}`,
		},
		{
			name: "json that does not parse", contentType: "application/x-amz-json-1.1", give: badJSON,
			wantErr: "does not parse",
		},
		{
			name: "form", contentType: "application/x-www-form-urlencoded; charset=utf-8",
			give: "Version=2010-03-31&Action=Publish&Attr.2=b&Attr.1=a&Attr.1=z",
			want: "Action=Publish&Attr.1=a&Attr.1=z&Attr.2=b&Version=2010-03-31",
		},
		{
			name: "form that does not parse", contentType: "application/x-www-form-urlencoded", give: "a=%zz",
			wantErr: "does not parse",
		},
		{name: "other type", contentType: "application/octet-stream", give: badJSON, want: badJSON},
		{name: "empty", contentType: json10, give: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sortBody(tt.contentType, []byte(tt.give))
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.want, string(got))
		})
	}
}

// Test_parseFlags checks that a run always names its containers apart: the
// suffix defaults to the process id, and an empty one is refused.
func Test_parseFlags(t *testing.T) {
	base := []string{"-a-endpoint", "http://a", "-b-endpoint", "http://b"}

	opts, err := parseFlags(base, io.Discard)
	require.NoError(t, err)
	assert.Equal(t, strconv.Itoa(os.Getpid()), opts.suffix)
	assert.False(t, opts.partial(), "the default corpus is a full run")

	_, err = parseFlags(append(slices.Clone(base), "-name-suffix", ""), io.Discard)
	require.ErrorIs(t, err, errUsage)

	for _, extra := range [][]string{{"-case", "gen/update"}, {"-seed", "7"}, {"-generated", "10"}, {"-seed-base", "3"}} {
		opts, err := parseFlags(append(slices.Clone(base), extra...), io.Discard)
		require.NoError(t, err)
		assert.True(t, opts.partial(), "%v runs part of the corpus", extra)
	}
}

func Test_tableName(t *testing.T) {
	name := tableName("dynamodb/gen/update/seed=12")
	assert.Equal(t, "d-gen-update-seed-12", name)
	assert.False(t, strings.ContainsAny(name, "/= "))
}
