package main

import (
	"fmt"
	"reflect"
	"slices"
	"strconv"
)

// maxPaths bounds the differing paths a difference lists; the two answers are
// printed in full anyway. A difference with more ends its list with
// morePaths, which no known entry covers, so a call is never judged known on
// the paths that were listed alone.
const (
	maxPaths  = 12
	morePaths = "more paths differ than are listed"
)

// Difference is one call whose answers differ, or a call one side made and
// the other did not.
type Difference struct {
	ID      string  `json:"id"`
	Case    string  `json:"case"`
	Seed    uint64  `json:"seed,omitzero"`
	Index   int     `json:"index"`
	Service string  `json:"service"`
	Op      string  `json:"op"`
	Phase   string  `json:"phase"`
	Request any     `json:"request,omitzero"`
	A       *Answer `json:"a,omitzero"`
	B       *Answer `json:"b,omitzero"`
	// Paths are where the answers differ that no header or pattern entry
	// covers; Covered are the ones such an entry covers, with its reason.
	Paths   []string `json:"paths"`
	Covered []string `json:"covered,omitzero"`
	// PinA and PinB are each side's answer as a known entry names it (pinOf).
	PinA string `json:"pin_a"`
	PinB string `json:"pin_b"`
	// Known is the known-differences entry that lists it, if any.
	Known *Known `json:"known,omitzero"`
	// Mismatch is an entry listed under this ID whose operation or pin no
	// longer matches the call, so it does not cover it.
	Mismatch *Known `json:"mismatch,omitzero"`
}

// callID names call i (1-based) of a case: the key of the known-differences file.
func callID(caseName string, i int) string {
	return caseName + "#" + strconv.Itoa(i)
}

// compareCalls compares two sides' calls of one case in order.
func compareCalls(c *Case, a, b []Call) []Difference {
	var diffs []Difference

	for i := range max(len(a), len(b)) {
		d := Difference{ID: callID(c.Name, i+1), Case: c.Name, Seed: c.Seed, Index: i + 1}

		switch {
		case i >= len(a):
			d.Service, d.Op, d.Phase, d.Request, d.B = b[i].Service, b[i].Op, b[i].Phase, b[i].Request, &b[i].Answer
			d.Paths = []string{"call made on b only"}
		case i >= len(b):
			d.Service, d.Op, d.Phase, d.Request, d.A = a[i].Service, a[i].Op, a[i].Phase, a[i].Request, &a[i].Answer
			d.Paths = []string{"call made on a only"}
		default:
			d.Service, d.Op, d.Phase, d.Request = a[i].Service, a[i].Op, a[i].Phase, a[i].Request
			d.A, d.B = &a[i].Answer, &b[i].Answer
			if a[i].Op != b[i].Op {
				d.Paths = []string{fmt.Sprintf("operation: a called %s, b called %s", a[i].Op, b[i].Op)}

				break
			}

			if !reflect.DeepEqual(a[i].Request, b[i].Request) {
				d.Paths = append(d.Paths, "request differs (built from an earlier answer)")
			}

			d.Paths = capPaths(diffPaths(toTree(a[i].Answer), toTree(b[i].Answer), "", d.Paths))
		}

		if len(d.Paths) > 0 {
			d.PinA, d.PinB = pinOf(d.A), pinOf(d.B)
			diffs = append(diffs, d)
		}
	}

	return diffs
}

// capPaths cuts a list diffPaths built to maxPaths, ending it with morePaths
// when it held more.
func capPaths(paths []string) []string {
	if len(paths) > maxPaths {
		return append(paths[:maxPaths], morePaths)
	}

	return paths
}

// diffMaps appends the paths at which two objects differ, member by member in
// name order.
func diffMaps(am, bm map[string]any, path string, out []string) []string {
	keys := make([]string, 0, len(am)+len(bm))
	for k := range am {
		keys = append(keys, k)
	}

	for k := range bm {
		if _, ok := am[k]; !ok {
			keys = append(keys, k)
		}
	}

	slices.Sort(keys)

	for _, k := range keys {
		av, inA := am[k]
		bv, inB := bm[k]

		// A JSON null on the wire is a member that was sent; it is not the
		// absent member it would equal as a value.
		switch {
		case inA && !inB && av == nil:
			out = append(out, path+"."+k+": null on a, absent on b")
		case inB && !inA && bv == nil:
			out = append(out, path+"."+k+": absent on a, null on b")
		default:
			out = diffPaths(av, bv, path+"."+k, out)
		}

		if len(out) > maxPaths {
			return out
		}
	}

	return out
}

// diffPaths appends the paths at which a and b differ, stopping once it holds
// more than maxPaths.
func diffPaths(a, b any, path string, out []string) []string {
	if len(out) > maxPaths {
		return out
	}

	am, aMap := a.(map[string]any)
	bm, bMap := b.(map[string]any)

	if aMap && bMap {
		return diffMaps(am, bm, path, out)
	}

	as, aList := a.([]any)
	bs, bList := b.([]any)

	if aList && bList && len(as) == len(bs) {
		for i := range as {
			out = diffPaths(as[i], bs[i], path+"["+strconv.Itoa(i)+"]", out)
		}

		return out
	}

	if reflect.DeepEqual(a, b) {
		return out
	}

	if path == "" {
		path = "."
	}

	switch {
	case a == nil:
		return append(out, path+": only b has it")
	case b == nil:
		return append(out, path+": only a has it")
	case aList && bList:
		return append(out, fmt.Sprintf("%s: a has %d entries, b has %d", path, len(as), len(bs)))
	default:
		return append(out, path)
	}
}
