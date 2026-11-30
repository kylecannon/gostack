package main

import (
	"slices"
	"strings"
	"time"
)

// Every normalization the harness applies is in this file. A normalized value
// is replaced by a placeholder before the two sides are compared, so the field
// is checked for presence only: its content is not being checked. Keep the
// list small; each rule names why the value cannot match across two
// independent servers.

// normalized is what a normalized value becomes.
const normalized = "<normalized>"

// rule rewrites the value under one map key, at any depth of a request,
// answer or error, for one service ("" for every service).
type rule struct {
	service string
	field   string
	why     string
	apply   func(v any) any
}

// rules is the full list. Two more apply to every value of every service and
// are not keyed by field: a time.Time becomes "<timestamp>" (the clock at the
// call), and the members of a string, number or binary set (an attribute value
// {"SS"|"NS"|"BS": [...]}) are sorted, because DynamoDB documents a set as
// unordered and each server keeps its own order.
var rules = []rule{
	{
		service: serviceDynamoDB, field: "TableId", apply: replace,
		why: "a random UUID chosen at CreateTable",
	},
	{
		service: serviceDynamoDB, field: "LatestStreamLabel", apply: replace,
		why: "the stream's creation time",
	},
	{
		service: serviceDynamoDB, field: "LatestStreamArn", apply: streamLabel,
		why: "ends with the stream label, the stream's creation time; the rest of the ARN is checked",
	},
	{
		service: serviceDynamoDB, field: "StreamArn", apply: streamLabel,
		why: "ends with the stream label, the stream's creation time; the rest of the ARN is checked",
	},
	{
		service: serviceDynamoDB, field: "NextToken", apply: replace,
		why: "an opaque continuation token (ExecuteStatement, ListTagsOfResource); each server encodes its own",
	},
}

// replace normalizes any present value.
func replace(any) any { return normalized }

// streamLabel replaces the label after "/stream/" in a stream ARN.
func streamLabel(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}

	const marker = "/stream/"
	if i := strings.LastIndex(s, marker); i >= 0 {
		return s[:i+len(marker)] + normalized
	}

	return s
}

// normalize applies the rules of service to a tree in place and returns it.
func normalize(service string, v any) any {
	switch x := v.(type) {
	case time.Time:
		return "<timestamp>"
	case map[string]any:
		for k, child := range x {
			x[k] = normalizeField(service, k, normalize(service, child))
		}

		sortSet(x)

		return x
	case []any:
		for i, child := range x {
			x[i] = normalize(service, child)
		}

		return x
	default:
		return v
	}
}

func normalizeField(service, field string, v any) any {
	for _, r := range rules {
		if r.field == field && (r.service == "" || r.service == service) {
			return r.apply(v)
		}
	}

	return v
}

// sortSet sorts the members of a set attribute value.
func sortSet(m map[string]any) {
	if len(m) != 1 {
		return
	}

	for _, key := range []string{"SS", "NS", "BS"} {
		members, ok := m[key].([]any)
		if !ok {
			continue
		}

		slices.SortFunc(members, func(a, b any) int {
			as, _ := a.(string)
			bs, _ := b.(string)

			return strings.Compare(as, bs)
		})
	}
}
