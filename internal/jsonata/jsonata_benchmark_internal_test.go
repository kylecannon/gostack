package jsonata

import (
	"context"
	"strconv"
	"strings"
	"testing"
)

// benchExprs are the expression shapes a Step Functions state applies: a
// field path, a predicate filter, a mapping with a lambda and a string
// function, and an aggregation into a constructed object.
var benchExprs = []struct {
	name string
	expr string
}{
	{"path", "order.items.price"},
	{"filter", "order.items[price > 50 and qty >= 2].sku"},
	{"map", "$map(order.items, function($i){ $uppercase($i.sku) & '-' & $string($i.qty) })"},
	{"aggregate", "{'total': $sum(order.items.(price * qty)), 'skus': $join(order.items.sku, ','), " +
		"'count': $count(order.items)}"},
}

// benchItems is the number of line items in the evaluated document: 10 is a
// small state input (under 1 KiB), 1000 is about 64 KiB.
var benchItems = []int{10, 1000}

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
