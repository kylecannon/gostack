package jsonata

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"
)

// benchExprs are the expression shapes a Step Functions state applies: a
// field path, a predicate filter, a mapping with a lambda and a string
// function, an aggregation into a constructed object, then a regex walked
// match by match, a regex replace, $eval, date formatting and number
// formatting over every item.
var benchExprs = []struct {
	name string
	expr string
}{
	{"path", "order.items.price"},
	{"filter", "order.items[price > 50 and qty >= 2].sku"},
	{"map", "$map(order.items, function($i){ $uppercase($i.sku) & '-' & $string($i.qty) })"},
	{"aggregate", "{'total': $sum(order.items.(price * qty)), 'skus': $join(order.items.sku, ','), " +
		"'count': $count(order.items)}"},
	{"regex", "$count($match($join(order.items.sku, ' '), /sku-[0-9]+/))"},
	{"replace", "$replace($join(order.items.sku, ','), /-([0-9])/, '_$1')"},
	{"eval", "$eval('$sum(items.price)', order)"},
	{"datetime", "order.items.$fromMillis(qty * 86400000, '[Y0001]-[M01]-[D01] [H01]:[m01]')"},
	{"formatNumber", "order.items.$formatNumber(price, '#,##0.00')"},
}

// benchItems is the number of line items in the evaluated document: 10 is a
// small state input (under 1 KiB), 1000 is about 64 KiB and 4000 about
// 256 KiB, the largest payload Step Functions passes between states.
var benchItems = []int{10, 1000, 4000}

func benchDocument(items int) []byte {
	var b strings.Builder
	b.WriteString(`{"order":{"id":"o-1","items":[`)
	for i := range items {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"sku":"sku-` + strconv.Itoa(i) + `","price":` + strconv.Itoa(i%100) + `.5,`)
		b.WriteString(`"qty":` + strconv.Itoa(i%5) + `,"tags":["a","b"]}`)
	}
	b.WriteString(`]}}`)
	return []byte(b.String())
}

// BenchmarkParse compiles each expression shape.
func BenchmarkParse(b *testing.B) {
	for _, tt := range benchExprs {
		b.Run("expr="+tt.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, err := Compile(tt.expr, Options{})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkEvaluate evaluates each compiled expression shape against a
// document of 10 and 1000 line items.
func BenchmarkEvaluate(b *testing.B) {
	for _, items := range benchItems {
		doc := benchDocument(items)
		input, err := DecodeJSON(doc)
		if err != nil {
			b.Fatal(err)
		}
		for _, tt := range benchExprs {
			e, err := Compile(tt.expr, Options{})
			if err != nil {
				b.Fatal(err)
			}
			b.Run("expr="+tt.name+"/items="+strconv.Itoa(items), func(b *testing.B) {
				b.SetBytes(int64(len(doc)))
				b.ReportAllocs()
				for b.Loop() {
					_, err := e.Evaluate(context.Background(), input, nil)
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// regexPatterns are the patterns BenchmarkRegexSearch searches with, a
// literal prefix and a wide pattern, neither of which matches regexSubject,
// so each search reads all of it. A search whose subject length times the
// pattern's program size passes longSearch reads the subject through a
// tickingReader rather than searching the string, and each pattern's
// subjects, in KiB, are one under that length and one over
// (Test_regexBenchmarkPaths holds them there): the literal prefix's
// threshold falls between 64 and 128 KiB, the wide pattern's between 8 and
// 16 KiB.
//
// The wide pattern's 64 and 256 KiB subjects are left out: they took 10.9
// and 43 ms on an Apple M1, past the 8 ms a cell is held to.
var regexPatterns = []struct {
	name, pattern string
	subjects      []int
}{
	{"literal", "sku-9999[0-9]", []int{64, 128}},
	{"wide", "a.{100}b", []int{8, 16}},
}

// regexSubject is kib KiB of text with an a every eight characters, which
// starts a thread of the wide pattern's search at each.
func regexSubject(kib int) string {
	return strings.Repeat("abc def ", kib<<10/8)
}

// BenchmarkRegexSearch searches a subject for a pattern in an evaluation
// with a timeout, which is what puts a long search on the reader.
func BenchmarkRegexSearch(b *testing.B) {
	for _, p := range regexPatterns {
		e, err := Compile("$contains($, /"+p.pattern+"/)", Options{Timeout: time.Minute})
		if err != nil {
			b.Fatal(err)
		}
		for _, kib := range p.subjects {
			subject := regexSubject(kib)
			b.Run("pattern="+p.name+"/subject="+strconv.Itoa(kib)+"KiB", func(b *testing.B) {
				b.SetBytes(int64(len(subject)))
				b.ReportAllocs()
				for b.Loop() {
					got, err := e.Evaluate(context.Background(), subject, nil)
					found, ok := got.(bool)
					if err != nil || !ok || found {
						b.Fatal(got, err)
					}
				}
			})
		}
	}
}

// BenchmarkDecodeJSON decodes the documents BenchmarkEvaluate uses.
func BenchmarkDecodeJSON(b *testing.B) {
	for _, items := range benchItems {
		doc := benchDocument(items)
		b.Run("items="+strconv.Itoa(items), func(b *testing.B) {
			b.SetBytes(int64(len(doc)))
			b.ReportAllocs()
			for b.Loop() {
				_, err := DecodeJSON(doc)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
