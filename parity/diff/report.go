package main

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
)

// shownPerSignature bounds how many differences of one signature the report
// prints in full; the rest are listed by ID.
const shownPerSignature = 5

// signature buckets a difference for ranking: the operation, the first path
// that differs, and each side's outcome (ok or the error code).
func signature(d *Difference) string {
	path := ""

	switch {
	case len(d.Paths) > 0:
		path = d.Paths[0]
	case len(d.Covered) > 0:
		path = d.Covered[0]
	default:
	}

	return fmt.Sprintf("%s | %s | a %s, b %s", d.Op, path, outcome(d.A), outcome(d.B))
}

func outcome(a *Answer) string {
	switch {
	case a == nil:
		return "no call"
	case a.Error != nil:
		return a.Error.Code
	default:
		return "ok"
	}
}

// rank is one signature and the differences under it.
type rank struct {
	Signature string
	Diffs     []*Difference
}

// ranked groups differences by signature, most frequent first.
func ranked(diffs []*Difference) []rank {
	groups := map[string][]*Difference{}
	for _, d := range diffs {
		groups[signature(d)] = append(groups[signature(d)], d)
	}

	out := make([]rank, 0, len(groups))
	for _, sig := range slices.Sorted(maps.Keys(groups)) {
		out = append(out, rank{Signature: sig, Diffs: groups[sig]})
	}

	slices.SortStableFunc(out, func(a, b rank) int { return cmp.Compare(len(b.Diffs), len(a.Diffs)) })

	return out
}

// runInfo describes a run for the report's header.
type runInfo struct {
	A, B     string
	Services []string
	Cases    int
	Calls    int
	// Facts counts the facts the cases recorded on one side (Session.fact),
	// which are compared like calls but send nothing.
	Facts int
	// Finished lists the services whose corpus ran to its end. Stopped is
	// the error that ended the run early, empty when none did.
	Finished []string
	Stopped  string
	// Succeeded counts, by service, side a's calls that answered without an
	// error. A corpus with none compares nothing but failures.
	Succeeded map[string]int
}

// writeReport writes the markdown report: the summary, the ranked signatures
// of the new differences, then every difference grouped by operation, with
// its seed, request and both answers.
func writeReport(w io.Writer, info runInfo, v *verdict) error {
	var b strings.Builder

	fmt.Fprint(&b, "# Differential parity report\n\n")
	fmt.Fprintf(&b, "- a: %s\n- b: %s\n- services: %s\n", info.A, info.B, strings.Join(info.Services, ", "))
	fmt.Fprintf(&b, "- cases: %d, calls per side: %d, facts per side: %d\n", info.Cases, info.Calls, info.Facts)
	fmt.Fprintf(&b, "- new differences: %d, known: %d, stale known entries: %d, idle: %d\n",
		len(v.New), len(v.Known), len(v.Stale), len(v.Idle))

	if info.Stopped != "" {
		fmt.Fprintf(&b, "- stopped: %s; this report holds the services that finished before it: %s\n",
			info.Stopped, strings.Join(info.Finished, ", "))
	}

	b.WriteString("\n")

	writeRules(&b, info.Services)
	writeEntries(&b, "Stale known entries",
		"Listed as known, but covering no difference: remove or re-pin them.", v.Stale)
	writeEntries(&b, "Idle known entries",
		"Header and pattern entries that covered nothing in this run over part of the corpus; "+
			"only a full run judges them.", v.Idle)

	writeRanked(&b, "New differences, ranked", v.New)
	writeByOperation(&b, "New differences by operation", v.New)
	writeByOperation(&b, "Known differences by operation", v.Known)

	_, err := io.WriteString(w, b.String())
	if err != nil {
		return fmt.Errorf("write report: %w", err)
	}

	return nil
}

func writeEntries(b *strings.Builder, title, lead string, entries []*staleEntry) {
	if len(entries) == 0 {
		return
	}

	fmt.Fprintf(b, "## %s\n\n%s\n\n", title, lead)

	byName := func(a, b *staleEntry) int { return cmp.Compare(a.name(), b.name()) }
	for _, k := range slices.SortedFunc(slices.Values(entries), byName) {
		fmt.Fprintf(b, "- `%s` (%s): %s\n", k.name(), k.Reason, k.Why)
	}

	b.WriteString("\n")
}

// writeRules lists the rules of the run's services, then those of every
// registered service with no corpus (SQS), whose rules apply to the calls
// the cases make to it.
func writeRules(b *strings.Builder, run []string) {
	b.WriteString("## Normalized values\n\n")
	b.WriteString("A normalized value is checked for presence only, unless its rule names the part that is compared.\n\n")
	b.WriteString("- every timestamp a decoded answer holds; wire body numbers compare as values\n")

	names := slices.Clone(run)

	for _, name := range slices.Sorted(maps.Keys(services)) {
		if services[name].corpus == nil {
			names = append(names, name)
		}
	}

	for _, svc := range names {
		sr := rulesOf(svc)
		if sr == nil {
			continue
		}

		for _, r := range sr.fields {
			ops := ""
			if len(r.ops) > 0 {
				ops = " (" + strings.Join(r.ops, ", ") + ")"
			}

			fmt.Fprintf(b, "- %s `%s`%s: %s\n", svc, strings.Join(r.shown(sr), "`, `"), ops, r.why)
		}

		if sr.sets != "" {
			fmt.Fprintf(b, "- %s set member order: %s\n", svc, sr.sets)
		}

		if sr.message != nil {
			fmt.Fprintf(b, "- %s error messages: %s\n", svc, sr.messageWhy)
		}

		for _, h := range sr.headers {
			if h.normalize {
				fmt.Fprintf(b, "- %s header `%s`, presence only: %s\n", svc, h.name, h.why)
			}
		}
	}

	b.WriteString("\n")
}

func writeRanked(b *strings.Builder, title string, diffs []*Difference) {
	if len(diffs) == 0 {
		return
	}

	fmt.Fprintf(b, "## %s\n\n| # | count | signature (operation, first differing path, outcomes) | example |\n", title)
	b.WriteString("|---|---|---|---|\n")

	for i, r := range ranked(diffs) {
		fmt.Fprintf(b, "| %d | %d | `%s` | `%s` |\n", i+1, len(r.Diffs), r.Signature, r.Diffs[0].ID)
	}

	b.WriteString("\n")
}

func writeByOperation(b *strings.Builder, title string, diffs []*Difference) {
	if len(diffs) == 0 {
		return
	}

	byOp := map[string][]*Difference{}
	for _, d := range diffs {
		byOp[d.Op] = append(byOp[d.Op], d)
	}

	fmt.Fprintf(b, "## %s\n\n", title)

	for _, op := range slices.Sorted(maps.Keys(byOp)) {
		fmt.Fprintf(b, "### %s (%d)\n\n", op, len(byOp[op]))

		for _, r := range ranked(byOp[op]) {
			fmt.Fprintf(b, "#### `%s` (%d)\n\n", r.Signature, len(r.Diffs))

			for i, d := range r.Diffs {
				if i == shownPerSignature {
					fmt.Fprintf(b, "and %d more: %s\n\n", len(r.Diffs)-i, idList(r.Diffs[i:]))

					break
				}

				writeDifference(b, d)
			}
		}
	}
}

func idList(diffs []*Difference) string {
	ids := make([]string, len(diffs))
	for i, d := range diffs {
		ids[i] = "`" + d.ID + "`"
	}

	return strings.Join(ids, ", ")
}

func writeDifference(b *strings.Builder, d *Difference) {
	fmt.Fprintf(b, "- `%s` (%s call %d)", d.ID, d.Phase, d.Index)

	if d.Seed != 0 {
		fmt.Fprintf(b, ", seed %d", d.Seed)
	}

	if d.Known != nil {
		fmt.Fprintf(b, ", known: %s", d.Known.Reason)

		if d.Known.Note != "" {
			fmt.Fprintf(b, " (%s)", d.Known.Note)
		}
	}

	if d.Mismatch != nil {
		fmt.Fprintf(b, ", listed with another pin: op %s, a `%s`, b `%s`", d.Mismatch.Op, d.Mismatch.A, d.Mismatch.B)
	}

	fmt.Fprintf(b, "\n  - differs at: %s\n", strings.Join(d.Paths, "; "))

	if len(d.Covered) > 0 {
		fmt.Fprintf(b, "  - covered by a header or pattern entry: %s\n", strings.Join(d.Covered, "; "))
	}

	fmt.Fprintf(b, "  - pin: op `%s`, a `%s`, b `%s`\n", d.Op, d.PinA, d.PinB)
	fmt.Fprintf(b, "  - request: `%s`\n  - a: `%s`\n  - b: `%s`\n\n", compact(d.Request), compact(d.A), compact(d.B))
}

// maxShown bounds one request or answer in the report; differences.json has
// them whole.
const maxShown = 4000

// canonical writes a tree whole, as one line of JSON with sorted keys: the
// form a pin hashes and a sorted list orders by.
func canonical(v any) string {
	out, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		return fmt.Sprintf("<%v>", err)
	}

	return string(out)
}

// compact is canonical cut to maxShown bytes, for display.
func compact(v any) string {
	out := canonical(v)

	if len(out) > maxShown {
		return fmt.Sprintf("%s... (%d bytes)", out[:maxShown], len(out))
	}

	return out
}

// writeJSON writes every difference of the verdict as indented JSON, for tools.
func writeJSON(w io.Writer, v *verdict) error {
	doc := map[string]any{"new": v.New, "known": v.Known, "stale": v.Stale, "idle": v.Idle}

	err := json.MarshalWrite(w, doc, json.Deterministic(true), jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("write differences: %w", err)
	}

	return nil
}
