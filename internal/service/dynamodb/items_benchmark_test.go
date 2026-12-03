package dynamodb_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/stretchr/testify/require"
)

// The item benchmark matrix (docs/standards.md, "Benchmarks"): PutItem and
// GetItem through the real gateway, in process, across item size and
// concurrency. Sub-benchmark names carry the axes, for example
//
//	BenchmarkPutItem/payload=4KiB/concurrency=16
//	BenchmarkGetItem/payload=399KiB/concurrency=1/text=cjk
//
// At concurrency 16 one iteration is 16 simultaneous calls, each on its own
// key, so ns/op and the byte rate are per sixteen calls. The largest payload
// keeps the item just under DynamoDB's 400 KB limit.
//
// PutItem and GetItem also have a text axis, at concurrency 1: the item's
// string is non-ASCII or escape-dense text, which json quotes differently from
// the ASCII of the other cells. Its value changes nothing else a call does.
// PutItem has a body axis at concurrency 1 too, for example
//
//	BenchmarkPutItem/payload=399KiB/concurrency=1/body=ascii
//
// A family runs its cells at concurrency 1 before its cells at 16 and 64. The
// json encoder keeps the large response buffers (over 256 KiB) that a burst of
// callers grew, up to 32 MiB of them, for as long as calls go on, and the
// collector paces itself by the live heap: a cell at concurrency 1 that follows
// a cell of large bodies at 16 or 64 inherits them in some runs and not in
// others, and its time and allocations spread by 5 to 12% on the base side
// alone (SQ-548).

var (
	itemPayloads    = []itemPayload{{"100B", 100}, {"4KiB", 4 << 10}, {"399KiB", 399 << 10}}
	itemConcurrency = []int{1, 16, 64}

	// itemSerial is the concurrency of one caller and itemParallel the others,
	// for a family that has a cell at 1 of another shape to run between them.
	itemSerial   = itemConcurrency[:1]
	itemParallel = itemConcurrency[1:]
)

const benchTable = "bench"

// itemText is a point on the text axis: whole units of the text, then ASCII
// to make up the size.
type itemText struct {
	name string
	unit string
}

// itemTexts are two-byte Latin among ASCII, three-byte CJK, four-byte emoji,
// json text, a third of it escaped quotes, Vietnamese, CJK and ASCII
// alternating, pretty-printed json, escaped quotes among newlines, and log
// lines, a newline every 76 bytes with no quote between.
var itemTexts = []itemText{
	{"latin", "caf\u00e9 na\u00efve "},
	{"cjk", "\u65e5\u672c\u8a9e\u30c6\u30ad\u30b9\u30c8"},
	{"emoji", "\U0001f389\U0001f680\u2728"},
	{"json", `{"k":"v","n":1},`},
	{"viet", "Ti\u1ebfng Vi\u1ec7t c\u00f3 nhi\u1ec1u d\u1ea5u thanh \u0111i\u1ec7u "},
	{"cjkascii", "\u65e5a\u672cb\u8a9ec"},
	{"jsonpretty", "{\n  \"name\": \"value\",\n  \"count\": 12\n}\n"},
	{"lines", "2026-12-02T18:00:00Z INFO request served path=/items/42 status=200 took=3ms\n"},
}

// itemTextPayloads are the sizes of the text cells.
var itemTextPayloads = itemPayloads[1:]

func (t itemText) value(n int) string {
	return strings.Repeat(t.unit, n/len(t.unit)) + strings.Repeat("x", n%len(t.unit))
}

type itemPayload struct {
	name string
	size int
}

// maxIterationPutBytes is the most bytes of items one iteration of PutItem
// carries, workers times the payload. A cell over it is left out
// (tooSlowToGate), as the slowest of its runs has to be at most 8 ms. On the
// gate's runners (ten runs, bench run 45505878281 of PR 84) PutItem at 399 KiB
// and concurrency 64, 25.5 MB, took 12.3 to 14.1 ms, and 14.0 to 16.8 ms with
// persist=on; at 16, 6.4 MB, it took 3.7 to 4.0 ms, and 4.2 to 4.5 ms with
// persist=on, which the budget keeps. On the slower runner of bench run
// 45732740061 (1.65 times this family's time) the cells at 16 took 5.1 to
// 6.0 ms and, with persist=on, 5.8 to 7.1 ms: the dearest cell kept, over the
// 6.5 ms margin and under 8. GetItem reads the same bytes in at most
// 4.4 ms (399 KiB at 64), so keeps every cell (unbudgeted).
const maxIterationPutBytes = 8 << 20

// itemMatrix runs one sub-benchmark for every payload at every concurrency
// whose iteration carries at most budget bytes, each on a fresh stack holding
// the table bench, keyed by id.
func itemMatrix(b *testing.B, budget int, run func(b *testing.B, s *stack, p itemPayload, workers int)) {
	b.Helper()
	itemMatrixOn(b, newStack, itemConcurrency, budget, run)
}

// itemMatrixOn is itemMatrix on the stacks mk builds, at the concurrencies
// given, which it runs one after another, in order.
func itemMatrixOn(
	b *testing.B,
	mk func(testing.TB) *stack,
	concurrencies []int,
	budget int,
	run func(b *testing.B, s *stack, p itemPayload, workers int),
) {
	b.Helper()

	for _, workers := range concurrencies {
		for _, payload := range itemPayloads {
			if tooSlowToGate(payload.size*workers, budget) {
				continue
			}

			b.Run(fmt.Sprintf("payload=%s/concurrency=%d", payload.name, workers), func(b *testing.B) {
				s := mk(b)
				s.ok(b, opCreate, hashTable(benchTable))
				run(b, s, payload, workers)
			})
		}
	}
}

// putBody is a PutItem body for the item keyed k-worker with a d of size bytes.
func putBody(worker, size int) string {
	return putValue(worker, strings.Repeat("x", size))
}

// putValue is a PutItem body for the item keyed k-worker with d the string d.
func putValue(worker int, d string) string {
	value, err := json.Marshal(d)
	if err != nil {
		panic(err)
	}

	return fmt.Sprintf(`{"TableName":%q,"Item":{"id":{"S":"k-%d"},"d":{"S":%s}}}`, benchTable, worker, value)
}

// getBody is a GetItem body for the item keyed k-worker.
func getBody(worker int) string {
	return fmt.Sprintf(`{"TableName":%q,"Key":{"id":{"S":"k-%d"}}}`, benchTable, worker)
}

// fanOut sends operation on workers goroutines at once, worker i with body(i),
// and returns the first answer that is not a 200.
func (s *stack) fanOut(b *testing.B, operation string, workers int, body func(worker int) string) error {
	b.Helper()

	errs := make([]error, workers)

	var wg sync.WaitGroup

	for worker := range workers {
		wg.Go(func() {
			got := s.call(b, usEast1, operation, body(worker))
			if got.status != http.StatusOK {
				errs[worker] = fmt.Errorf("%s answered %d: %s", operation, got.status, got.body)
			}
		})
	}

	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return err
		}
	}

	return nil
}

func BenchmarkPutItem(b *testing.B) {
	itemMatrix(b, maxIterationPutBytes, benchPut)
	benchPutTexts(b)
	benchPutBodies(b)
	b.Run(persistOn, func(b *testing.B) {
		itemMatrixOn(b, persistedStack, itemConcurrency, maxIterationPutBytes, benchPut)
	})
}

func benchPut(b *testing.B, s *stack, p itemPayload, workers int) {
	b.Helper()

	bodies := make([]string, workers)
	for worker := range workers {
		bodies[worker] = putBody(worker, p.size)
	}

	b.SetBytes(int64(p.size * workers))
	b.ReportAllocs()

	for b.Loop() {
		require.NoError(b, s.fanOut(b, opPut, workers, func(worker int) string { return bodies[worker] }))
	}
}

// benchPutTexts is BenchmarkPutItem's text axis: the item's d is each of
// itemTexts, so a put reads multi-byte text and escaped strings as well as
// ASCII.
func benchPutTexts(b *testing.B) {
	b.Helper()

	for _, p := range itemTextPayloads {
		for _, text := range itemTexts {
			b.Run(fmt.Sprintf("payload=%s/concurrency=1/text=%s", p.name, text.name), func(b *testing.B) {
				s := newStack(b)
				s.ok(b, opCreate, hashTable(benchTable))

				benchPutOne(b, s, putValue(0, text.value(p.size)), p.size)
			})
		}
	}
}

// indexedBenchTable is bench, keyed by id, with a global index on g that
// projects every attribute.
const indexedBenchTable = `{"TableName":"bench","BillingMode":"PAY_PER_REQUEST",` +
	`"KeySchema":[{"AttributeName":"id","KeyType":"HASH"}],` +
	`"AttributeDefinitions":[{"AttributeName":"id","AttributeType":"S"},{"AttributeName":"g","AttributeType":"S"}],` +
	`"GlobalSecondaryIndexes":[{"IndexName":"gall","KeySchema":[{"AttributeName":"g","KeyType":"HASH"}],` +
	`"Projection":{"ProjectionType":"ALL"}}]}`

// putBodies are the request shapes a put reads other than compact json of a
// plain item: boto3's separators, an item the packer refuses at once and so
// decodes (a number not written canonically, first), CJK text escaped as
// \uXXXX as boto3 writes non-ASCII, which the packer refuses at its first
// escape after the request's reader has read the whole item, and a table with
// an index the item is in.
var putBodies = []struct {
	name  string
	table string
	body  func(size int) string
}{
	{"spaced", hashTable(benchTable), func(size int) string {
		return strings.NewReplacer(`":`, `": `, `,"`, `, "`).Replace(putBody(0, size))
	}},
	{"fallback", hashTable(benchTable), func(size int) string {
		return strings.Replace(putBody(0, size), `"Item":{`, `"Item":{"n":{"N":"1.0"},`, 1)
	}},
	{"ascii", hashTable(benchTable), func(size int) string {
		return fmt.Sprintf(`{"TableName":%q,"Item":{"id":{"S":"k-0"},"d":{"S":"%s"}}}`,
			benchTable, asciiEscaped(itemTexts[1].value(size)))
	}},
	{"gsi", indexedBenchTable, func(size int) string {
		return strings.Replace(putBody(0, size), `"Item":{`, `"Item":{"g":{"S":"group"},`, 1)
	}},
}

// asciiEscaped writes each rune of s above 0x7f as json's ensure_ascii does,
// as \uXXXX or a surrogate pair above 0xFFFF, and every other byte as it is.
// It is for text with no quote, backslash or control byte, which ensure_ascii
// would escape too.
func asciiEscaped(s string) string {
	var out strings.Builder

	for _, r := range s {
		switch {
		case r < 0x80:
			out.WriteRune(r)
		case r <= 0xFFFF:
			fmt.Fprintf(&out, `\u%04x`, r)
		default:
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&out, `\u%04x\u%04x`, hi, lo)
		}
	}

	return out.String()
}

// benchPutBodies is BenchmarkPutItem's body axis, at concurrency 1.
func benchPutBodies(b *testing.B) {
	b.Helper()

	for _, p := range itemTextPayloads {
		for _, shape := range putBodies {
			b.Run(fmt.Sprintf("payload=%s/concurrency=1/body=%s", p.name, shape.name), func(b *testing.B) {
				s := newStack(b)
				s.ok(b, opCreate, shape.table)

				benchPutOne(b, s, shape.body(p.size), p.size)
			})
		}
	}
}

// benchPutOne puts body, an item of size bytes, on each iteration.
func benchPutOne(b *testing.B, s *stack, body string, size int) {
	b.Helper()

	b.SetBytes(int64(size))
	b.ReportAllocs()

	for b.Loop() {
		s.ok(b, opPut, body)
	}
}

// BenchmarkPutItemConditionFailed is a PutItem whose condition fails on the
// stored item it would replace, at concurrency 1: PutItem packs the item
// before it takes the table's lock, so this is what a refused put pays for
// the item it throws away. Names carry the payload, for example
//
//	BenchmarkPutItemConditionFailed/payload=4KiB
func BenchmarkPutItemConditionFailed(b *testing.B) {
	for _, payload := range itemPayloads {
		b.Run("payload="+payload.name, func(b *testing.B) {
			s := newStack(b)
			s.ok(b, opCreate, hashTable(benchTable))
			s.ok(b, opPut, putBody(0, payload.size))

			body := strings.TrimSuffix(putBody(0, payload.size), "}") +
				`,"ConditionExpression":"attribute_not_exists(id)"}`

			b.SetBytes(int64(payload.size))
			b.ReportAllocs()

			for b.Loop() {
				got := s.call(b, usEast1, opPut, body)
				require.Equal(b, http.StatusBadRequest, got.status, got.body)
			}
		})
	}
}

// BenchmarkDeleteItem deletes one stored item a call, with ReturnValues NONE
// or ALL_OLD; the put that stores it again runs with the timer stopped. Names
// carry the axes, for example
//
//	BenchmarkDeleteItem/payload=4KiB/return=ALL_OLD
func BenchmarkDeleteItem(b *testing.B) {
	for _, payload := range itemPayloads[:2] {
		for _, returned := range []string{"NONE", "ALL_OLD"} {
			b.Run(fmt.Sprintf("payload=%s/return=%s", payload.name, returned), func(b *testing.B) {
				s := newStack(b)
				s.ok(b, opCreate, hashTable(benchTable))

				put := putBody(0, payload.size)
				body := fmt.Sprintf(`{"TableName":%q,"Key":{"id":{"S":"k-0"}},"ReturnValues":%q}`, benchTable, returned)

				b.SetBytes(int64(payload.size))
				b.ReportAllocs()

				for b.Loop() {
					b.StopTimer()
					s.ok(b, opPut, put)
					b.StartTimer()

					s.ok(b, opDeleteI, body)
				}
			})
		}
	}
}

// BenchmarkGetItem runs its text cells, at concurrency 1, between the payload
// cells at 1 and the ones at 16 and 64, whose 399 KiB responses the text cells
// would otherwise inherit as large buffers.
func BenchmarkGetItem(b *testing.B) {
	run := func(b *testing.B, s *stack, p itemPayload, workers int) {
		for worker := range workers {
			s.ok(b, opPut, putBody(worker, p.size))
		}

		bodies := make([]string, workers)
		for worker := range workers {
			bodies[worker] = getBody(worker)
		}

		b.SetBytes(int64(p.size * workers))
		b.ReportAllocs()

		for b.Loop() {
			require.NoError(b, s.fanOut(b, opGet, workers, func(worker int) string { return bodies[worker] }))
		}
	}

	itemMatrixOn(b, newStack, itemSerial, unbudgeted, run)
	benchGetTexts(b)
	itemMatrixOn(b, newStack, itemParallel, unbudgeted, run)
}

// benchGetTexts is BenchmarkGetItem's text axis.
func benchGetTexts(b *testing.B) {
	b.Helper()

	for _, p := range itemTextPayloads {
		for _, text := range itemTexts {
			b.Run(fmt.Sprintf("payload=%s/concurrency=1/text=%s", p.name, text.name), func(b *testing.B) {
				s := newStack(b)
				s.ok(b, opCreate, hashTable(benchTable))
				s.ok(b, opPut, putValue(0, text.value(p.size)))

				body := getBody(0)

				b.SetBytes(int64(p.size))
				b.ReportAllocs()

				for b.Loop() {
					s.ok(b, opGet, body)
				}
			})
		}
	}
}
