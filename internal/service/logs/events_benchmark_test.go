package logs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kylecannon/gostack/internal/gateway"
	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/stretchr/testify/require"
)

// The event benchmark matrix (docs/standards.md, "Benchmarks"): PutLogEvents
// and FilterLogEvents through the real gateway handler, with no network
// between. Sub-benchmark names carry the axes, for example
//
//	BenchmarkPutLogEvents/persist=on/payload=64KiB/batch=1/stream=own/concurrency=16
//
// At concurrency 16 one iteration is 16 simultaneous calls, so ns/op is per
// sixteen calls. FilterLogEvents never marks Logs dirty, so it carries no
// persistence axis.

const (
	benchEndpoint = "http://localhost:4566/"
	benchGroup    = "/aws/lambda/bench"
	// benchKeep is how many bytes of events a PutLogEvents cell keeps before
	// it empties the state, untimed, so a long run does not grow the heap
	// without bound.
	benchKeep = 64 << 20
)

var (
	benchConcurrency = []int{1, 16, 64}
	// benchPayloads are a small message, a medium one and the largest AWS
	// takes: 256 KiB an event, less the 26 bytes it counts for each.
	benchPayloads = []struct {
		name string
		size int
	}{{"128B", 128}, {"64KiB", 64 << 10}, {"max", 256<<10 - eventOverhead}}
	benchAuth = "AWS4-HMAC-SHA256 Credential=test/20240101/us-east-1/logs/aws4_request, " +
		"SignedHeaders=host, Signature=x"
)

// sink is a ResponseWriter that keeps the status and drops the body.
type sink struct {
	header http.Header
	status int
}

func newSink() *sink { return &sink{header: http.Header{}, status: http.StatusOK} }

func (s *sink) Header() http.Header { return s.header }

func (s *sink) WriteHeader(status int) { s.status = status }

func (*sink) Write(p []byte) (int, error) { return len(p), nil }

// send serves one call of op with body and fails on any answer but 200.
func send(h http.Handler, w *sink, op string, body []byte) error {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, benchEndpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build %s: %w", op, err)
	}

	req.Header = http.Header{
		"Authorization": {benchAuth},
		"Content-Type":  {"application/x-amz-json-1.1"},
		"X-Amz-Target":  {"Logs_20140328." + op},
	}
	w.status = http.StatusOK
	clear(w.header)
	h.ServeHTTP(w, req)

	if w.status != http.StatusOK {
		return fmt.Errorf("%s answered %d", op, w.status)
	}

	return nil
}

// mustSend is send in setup, where a failure ends the benchmark.
func mustSend(b *testing.B, h http.Handler, op string, body any) {
	b.Helper()

	raw, err := json.Marshal(body)
	require.NoError(b, err)
	require.NoError(b, send(h, newSink(), op, raw))
}

// fanOut runs fn once on each of workers goroutines and returns the first error.
func fanOut(workers int, fn func(worker int) error) error {
	errs := make([]error, workers)

	var wg sync.WaitGroup

	for worker := range workers {
		wg.Go(func() { errs[worker] = fn(worker) })
	}

	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	return nil
}

// ownStream is the stream of a worker's own.
func ownStream(worker int) string { return fmt.Sprintf("own-%d", worker) }

// prepare creates the bench group, the stream the workers share and the
// stream of each.
func prepare(b *testing.B, h http.Handler, workers int) {
	b.Helper()

	mustSend(b, h, "CreateLogGroup", obj{kLogGroupName: benchGroup})
	mustSend(b, h, "CreateLogStream", obj{kLogGroupName: benchGroup, kLogStreamName: nameShared})

	for worker := range workers {
		mustSend(b, h, "CreateLogStream", obj{kLogGroupName: benchGroup, kLogStreamName: ownStream(worker)})
	}
}

// putCell is one cell of the PutLogEvents matrix.
type putCell struct {
	persisted bool
	payload   int
	batch     int
	shared    bool
	workers   int
}

const (
	// eventOverhead is what AWS counts for each event beside its message.
	eventOverhead = 26
	// maxBatchBytes is the most a PutLogEvents batch may hold in AWS, which
	// leaves out a batch of 10 events of the max payload.
	maxBatchBytes = 1 << 20
	// putBudget is the most event bytes one iteration of a cell sends, on 4
	// CPUs. It leaves out a batch of 10 of 64 KiB at 16 callers, 10 MiB, which
	// took 3.4 to 6.3 ms, at 64 callers, 40 MiB, 11.9 to 12.6 ms, and the max
	// payload at 64 callers, 16 MiB, 5.2 ms. The largest cells it keeps, 4 MiB
	// an iteration, took 1.2 to 3.6 ms.
	putBudget = 8 << 20
)

func (c putCell) bytes() int { return c.payload * c.batch * c.workers }

// stream is the stream a worker of the cell writes to.
func (c putCell) stream(worker int) string {
	if c.shared {
		return nameShared
	}

	return ownStream(worker)
}

// fits reports whether AWS takes the cell's batch and it is within the budget.
func (c putCell) fits() bool {
	return (c.payload+eventOverhead)*c.batch <= maxBatchBytes && c.bytes() <= putBudget
}

// BenchmarkPutLogEvents appends to one stream per caller or to one stream
// they share, a single event or a batch of 10, across the payload axis, with
// persistence off and then on.
func BenchmarkPutLogEvents(b *testing.B) {
	for _, persisted := range []bool{false, true} {
		for _, payload := range benchPayloads {
			for _, batch := range []int{1, 10} {
				for _, shared := range []bool{false, true} {
					for _, workers := range benchConcurrency {
						cell := putCell{persisted, payload.size, batch, shared, workers}
						if !cell.fits() {
							continue
						}

						name := fmt.Sprintf("payload=%s/batch=%d/stream=%s/concurrency=%d",
							payload.name, batch, map[bool]string{false: "own", true: nameShared}[shared], workers)
						if persisted {
							name = "persist=on/" + name
						}

						b.Run(name, func(b *testing.B) { benchPut(b, cell) })
					}
				}
			}
		}
	}
}

func benchPut(b *testing.B, cell putCell) {
	p := logs.New()

	// The persisted rows go through a real engine whose save is an hour away,
	// so they measure what a write adds by marking Logs dirty, not the save.
	var eng gateway.Dirtier
	if cell.persisted {
		engine := persist.New(persist.Config{
			PersistVarSet: true, BaseDir: b.TempDir(), Frequency: time.Hour,
			MountDetector: func(string) bool { return false },
		})
		engine.Register(logsName, p.Registration().Persist)
		b.Cleanup(func() { require.NoError(b, engine.Close(context.Background())) })
		eng = engine
	}

	h := handlerFor(b, p, eng)
	prepare(b, h, cell.workers)

	message := strings.Repeat("x", cell.payload)
	nowMilli := time.Now().UnixMilli()
	bodies := make([][]byte, cell.workers)
	sinks := make([]*sink, cell.workers)

	for worker := range cell.workers {
		events := make([]obj, cell.batch)
		for i := range events {
			events[i] = obj{kTimestamp: nowMilli, kMessage: message}
		}

		raw, err := json.Marshal(obj{
			kLogGroupName: benchGroup, kLogStreamName: cell.stream(worker), kLogEvents: events,
		})
		require.NoError(b, err)

		bodies[worker], sinks[worker] = raw, newSink()
	}

	kept := 0

	b.SetBytes(int64(cell.bytes()))
	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(cell.workers, func(worker int) error {
			return send(h, sinks[worker], "PutLogEvents", bodies[worker])
		})
		require.NoError(b, err)

		if kept += cell.bytes(); kept > benchKeep {
			b.StopTimer()
			p.Reset("", "")
			prepare(b, h, cell.workers)
			kept = 0
			b.StartTimer()
		}
	}
}

// filterPattern is the pattern axis of the FilterLogEvents matrix.
type filterPattern struct {
	name    string
	pattern string
	// decodes is set for a pattern that decodes each event it matches.
	decodes bool
}

// filterPatterns are no pattern, a term a quarter of the events hold, and a
// JSON comparison that holds for the same quarter.
var filterPatterns = []filterPattern{
	{"none", "", false}, {"term", "ERROR", false}, {"json", `{ $.level = "ERROR" }`, true},
}

// filterSizes are the events the group holds across its 4 streams.
var filterSizes = []int{100, 10_000}

const (
	// filterLimit is the page each FilterLogEvents call reads, as a client
	// that pages does.
	filterLimit = 1_000
	// decodeCost is what an event the pattern decodes costs, in events
	// returned: a page of 1,000 JSON matches took 1.8 ms, 1,000 plain ones
	// 0.27 ms.
	decodeCost = 8
	// filterBudget is the most events, weighted by decodeCost, one iteration
	// of a cell returns, on 4 CPUs. It leaves out the pages of 1,000 at 64
	// callers, which took 6.8 ms without a pattern and 7.9 ms with a term, and
	// the JSON pages of 1,000 at 16 callers, 9.7 ms, and at 64, 33 ms. The
	// largest cell it keeps, pages of 1,000 at 16 callers, took 1.9 to 2.1 ms.
	filterBudget = 16_000
)

// cost is the weighted events one iteration reads over n events: a page of
// the events, or of the quarter that a decoding pattern matches, each decoded.
func (p filterPattern) cost(n, workers int) int {
	page := min(filterLimit, n)
	if p.decodes {
		page = min(filterLimit, n/4) * (1 + decodeCost)
	}

	return page * workers
}

// BenchmarkFilterLogEvents reads a page of a group's events merged across its
// streams, with each kind of pattern.
func BenchmarkFilterLogEvents(b *testing.B) {
	for _, n := range filterSizes {
		for _, pattern := range filterPatterns {
			for _, workers := range benchConcurrency {
				if pattern.cost(n, workers) > filterBudget {
					continue
				}

				b.Run(fmt.Sprintf("events=%d/pattern=%s/concurrency=%d", n, pattern.name, workers), func(b *testing.B) {
					benchFilter(b, filterCell{events: n, streams: filterStreams, pattern: pattern.pattern, workers: workers})
				})
			}
		}
	}
}

// filterStreams is how many streams the group of a BenchmarkFilterLogEvents
// cell holds.
const filterStreams = 4

// filterStreamCounts are the streams of BenchmarkFilterLogEventsStreams. The
// 4 streams of the ladder are BenchmarkFilterLogEvents'
// events=10000/pattern=none/concurrency=1.
var filterStreamCounts = []int{100, 1_000}

// BenchmarkFilterLogEventsStreams reads a page of 1,000 of 10,000 events
// spread over many streams in turn, so that each event of the page comes from
// another stream than the one before it: the merge across streams is the cost.
// Before the merge kept its streams in a heap, a page over 1,000 streams took
// 1.73 to 1.75 ms on a 10-core Mac and 2.61 to 2.99 ms in a 4 CPU container;
// with the heap, 0.58 to 0.61 ms and 1.37 to 1.60 ms. Concurrency 16 is left
// out (docs/standards.md, "Benchmarks"): in the container it took 12.2 to 13.6
// ms at 100 streams and 18.8 to 26.5 ms at 1,000; BenchmarkFilterLogEvents
// covers the concurrency axis.
func BenchmarkFilterLogEventsStreams(b *testing.B) {
	for _, streams := range filterStreamCounts {
		b.Run(fmt.Sprintf("streams=%d/concurrency=1", streams), func(b *testing.B) {
			benchFilter(b, filterCell{events: 10_000, streams: streams, workers: 1})
		})
	}
}

// filterCell is one cell of a FilterLogEvents benchmark: a group holding
// events spread over streams in turn, read by workers callers with pattern.
type filterCell struct {
	events, streams, workers int
	pattern                  string
}

func benchFilter(b *testing.B, cell filterCell) {
	h := handlerFor(b, logs.New(), nil)
	mustSend(b, h, "CreateLogGroup", obj{kLogGroupName: benchGroup})

	n, streams, pattern, workers := cell.events, cell.streams, cell.pattern, cell.workers
	baseMilli := time.Now().UnixMilli() - int64(n)

	for s := range streams {
		name := fmt.Sprintf("s%d", s)
		mustSend(b, h, "CreateLogStream", obj{kLogGroupName: benchGroup, kLogStreamName: name})

		var events []obj

		for i := s; i < n; i += streams {
			level := "INFO"
			if i%4 == 0 {
				level = "ERROR"
			}

			events = append(events, obj{
				kTimestamp: baseMilli + int64(i),
				"message":  fmt.Sprintf(`{"level":"%s","requestId":"%08d","message":"handled request"}`, level, i),
			})

			if len(events) == 1_000 {
				mustSend(b, h, "PutLogEvents", obj{kLogGroupName: benchGroup, kLogStreamName: name, kLogEvents: events})
				events = events[:0]
			}
		}

		if len(events) > 0 {
			mustSend(b, h, "PutLogEvents", obj{kLogGroupName: benchGroup, kLogStreamName: name, kLogEvents: events})
		}
	}

	raw, err := json.Marshal(obj{kLogGroupName: benchGroup, "filterPattern": pattern, kLimit: filterLimit})
	require.NoError(b, err)

	sinks := make([]*sink, workers)
	for worker := range workers {
		sinks[worker] = newSink()
	}

	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(workers, func(worker int) error {
			return send(h, sinks[worker], "FilterLogEvents", raw)
		})
		require.NoError(b, err)
	}
}

// getSizes are the events of the stream a BenchmarkGetLogEvents cell reads.
var getSizes = []int{100, 10_000}

// getBudget is the most events one iteration of a BenchmarkGetLogEvents cell
// returns, as filterBudget weighs a page with no pattern. It leaves out pages
// of 1,000 at 64 callers: at 16 callers they took 4.9 to 5.5 ms in a 4 CPU
// container. The largest cell it keeps at 100 events, 64 callers, took 2.2 to
// 3.2 ms.
const getBudget = filterBudget

// BenchmarkGetLogEvents reads the first page of up to 1,000 events of a stream
// from its head, as a client that pages does.
func BenchmarkGetLogEvents(b *testing.B) {
	for _, n := range getSizes {
		for _, workers := range benchConcurrency {
			if min(filterLimit, n)*workers > getBudget {
				continue
			}

			b.Run(fmt.Sprintf("events=%d/concurrency=%d", n, workers), func(b *testing.B) {
				benchGet(b, n, workers)
			})
		}
	}
}

func benchGet(b *testing.B, n, workers int) {
	h := handlerFor(b, logs.New(), nil)
	mustSend(b, h, "CreateLogGroup", obj{kLogGroupName: benchGroup})
	mustSend(b, h, "CreateLogStream", obj{kLogGroupName: benchGroup, kLogStreamName: nameShared})

	baseMilli := time.Now().UnixMilli() - int64(n)
	events := make([]obj, 0, 1_000)

	for i := range n {
		events = append(events, obj{kTimestamp: baseMilli + int64(i), kMessage: fmt.Sprintf("request %08d handled", i)})

		if len(events) == cap(events) || i == n-1 {
			mustSend(b, h, "PutLogEvents", obj{kLogGroupName: benchGroup, kLogStreamName: nameShared, kLogEvents: events})
			events = events[:0]
		}
	}

	raw, err := json.Marshal(obj{
		kLogGroupName: benchGroup, kLogStreamName: nameShared, kLimit: filterLimit, kStartFromHead: true,
	})
	require.NoError(b, err)

	sinks := make([]*sink, workers)
	for worker := range workers {
		sinks[worker] = newSink()
	}

	b.ReportAllocs()

	for b.Loop() {
		err := fanOut(workers, func(worker int) error {
			return send(h, sinks[worker], "GetLogEvents", raw)
		})
		require.NoError(b, err)
	}
}
