package eventpattern_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/eventpattern"
)

// The matrix (docs/standards.md, "Benchmarks"): Compile and Match of a pattern
// by its shape, and Match across the event size axis (small, 64 KiB, and the
// 256 KiB an SQS message holds at most), for example
//
//	BenchmarkMatch/pattern=operators/event=64KiB
//
// The shapes are one key of exact values, five keys of exact values, every
// content filter Lambda's FilterCriteria take on one key each (prefix,
// suffix, numeric range, anything-but, exists, equals-ignore-case, wildcard),
// and an $or of two branches. Every event matches on the pattern's last
// alternative, so the matcher does the whole pattern's work. The filler
// records beside the keys are never named, and the event axis holds Match to
// not reading them: on an M1 Max a match took the same 0.5 to 4.4 µs at 512 B
// and at 256 KiB.

var benchShapes = []struct {
	name    string
	pattern string
}{
	{"exact-1", `{"body": {"key0": ["value-0", "value-1", "value-2"]}}`},
	{"exact-5", `{"body": {"key0": ["value-2"], "key1": ["value-2"], "key5": ["value-2"], ` +
		`"key3": ["value-2"], "key4": ["value-2"]}}`},
	{"operators", `{"body": {"key0": [{"prefix": "val"}], "key1": [{"suffix": "-2"}], ` +
		`"key2": [{"numeric": [">", 0, "<=", 5]}], "key3": [{"anything-but": ["other"]}], ` +
		`"key4": [{"exists": true}], "key5": [{"equals-ignore-case": "VALUE-2"}], ` +
		`"key6": [{"wildcard": "value-*"}]}}`},
	{"or", `{"$or": [{"body": {"key0": ["missing"]}}, {"body": {"key1": ["value-2"]}}]}`},
}

var benchEvents = []struct {
	name string
	size int
}{
	{"512B", 512},
	{"64KiB", 64 << 10},
	{"256KiB", 256 << 10},
}

// benchEvent is an SQS record whose body is a JSON object of about size
// bytes: the keys every shape names, then records of filler.
func benchEvent(b *testing.B, size int) any {
	b.Helper()

	var sb strings.Builder

	sb.Grow(size + 256)
	sb.WriteString(`{"key0":"value-2","key1":"value-2","key2":3,"key3":"value-2","key4":"value-2",` +
		`"key5":"value-2","key6":"value-2","records":[`)

	for i := 0; sb.Len() < size-64; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}

		fmt.Fprintf(&sb, `{"id":%d,"name":"record-%d","tags":["a","b"],"nested":{"key0":"other"}}`, i, i)
	}

	sb.WriteString("]}")

	var body any

	err := json.Unmarshal([]byte(sb.String()), &body)
	if err != nil {
		b.Fatal(err)
	}

	return map[string]any{"messageId": "m-1", "eventSource": "aws:sqs", "body": body}
}

func BenchmarkCompile(b *testing.B) {
	for _, shape := range benchShapes {
		b.Run("pattern="+shape.name, func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				_, err := eventpattern.Compile(shape.pattern)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkMatch(b *testing.B) {
	for _, shape := range benchShapes {
		p, err := eventpattern.Compile(shape.pattern)
		if err != nil {
			b.Fatal(err)
		}

		for _, size := range benchEvents {
			event := benchEvent(b, size.size)
			if !p.Match(event) {
				b.Fatalf("pattern %s does not match its event", shape.name)
			}

			b.Run(fmt.Sprintf("pattern=%s/event=%s", shape.name, size.name), func(b *testing.B) {
				b.ReportAllocs()

				for b.Loop() {
					p.Match(event)
				}
			})
		}
	}
}
