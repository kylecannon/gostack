package dynamodb_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Test_snapshot_loadsMainSortKeys restores testdata/snapshot-main-sortkeys.json,
// a snapshot that main wrote before the stored range keys were kept in their
// compact form, and replays the requests main answered from it: the scans,
// paged queries, comparisons, BETWEEN and begins_with over number, binary and
// string range keys, in the table and its indexes, forward and backward. Each
// answer is the one main gave (testdata/snapshot-main-sortkeys.golden.jsonl),
// except that a Scan's pages are compared as one chain: main read partitions
// in the order of their encoded hash values, and Scan now reads them in
// DynamoDB Local's (table.HashDigest), so each chain, from its first page to
// the one with no LastEvaluatedKey, must return the same items in any order.
// The restored table then saves as the file it was loaded from.
func Test_snapshot_loadsMainSortKeys(t *testing.T) {
	saved, err := os.ReadFile("testdata/snapshot-main-sortkeys.json")
	require.NoError(t, err)

	s := newStack(t)
	require.NoError(t, s.provider.Restore(bytes.NewReader(saved)))

	golden, err := os.Open("testdata/snapshot-main-sortkeys.golden.jsonl")
	require.NoError(t, err)

	defer func() { require.NoError(t, golden.Close()) }()

	scan := bufio.NewScanner(golden)
	scan.Buffer(nil, 1<<20)

	replayed, chains := 0, 0

	var chain *scanChain

	for scan.Scan() {
		var want struct {
			Op       string `json:"op"`
			Body     string `json:"body"`
			Response string `json:"response"`
		}

		require.NoError(t, json.Unmarshal(scan.Bytes(), &want))

		replayed++

		if want.Op == opScan {
			if chain == nil {
				chain = s.scanChain(t, want.Body)
			}

			if chain.add(t, want.Response) {
				chain.check(t)
				chain = nil
				chains++
			}

			continue
		}

		require.Nil(t, chain, "a Scan chain that does not end")

		got := s.call(t, usEast1, want.Op, want.Body)
		require.Equal(t, 200, got.status, got.body)
		require.JSONEq(t, want.Response, got.body, "%s %s", want.Op, want.Body)
	}

	require.NoError(t, scan.Err())
	require.Nil(t, chain, "a Scan chain that does not end")
	require.Greater(t, replayed, 100)
	require.Equal(t, 5, chains)
	require.Equal(t, string(saved), string(snapshotOf(t, s.provider)))
}

// scanChain is a paged Scan read to its end, against the pages main gave.
type scanChain struct {
	body      string
	got, want []string
}

// scanChain reads every page of the Scan body, which carries no
// ExclusiveStartKey, following its own LastEvaluatedKey.
func (s *stack) scanChain(t *testing.T, body string) *scanChain {
	t.Helper()

	var req map[string]any

	require.NoError(t, json.Unmarshal([]byte(body), &req))
	require.NotContains(t, req, "ExclusiveStartKey", "a Scan chain starts at its first page")

	c := &scanChain{body: body}

	for {
		page := s.ok(t, opScan, mustJSON(t, req))
		c.got = append(c.got, chainItems(t, page["Items"])...)

		last, ok := page["LastEvaluatedKey"]
		if !ok {
			return c
		}

		req["ExclusiveStartKey"] = last
	}
}

// add takes one of main's pages and reports whether it was the last.
func (c *scanChain) add(t *testing.T, response string) bool {
	t.Helper()

	var page map[string]any

	require.NoError(t, json.Unmarshal([]byte(response), &page))

	c.want = append(c.want, chainItems(t, page["Items"])...)
	_, more := page["LastEvaluatedKey"]

	return !more
}

func (c *scanChain) check(t *testing.T) {
	t.Helper()
	require.ElementsMatch(t, c.want, c.got, "Scan chain %s", c.body)
}

// chainItems is each item of a page as its json.
func chainItems(t *testing.T, items any) []string {
	t.Helper()

	list, ok := items.([]any)
	require.True(t, ok)

	out := make([]string, 0, len(list))
	for _, item := range list {
		out = append(out, mustJSON(t, item))
	}

	return out
}
