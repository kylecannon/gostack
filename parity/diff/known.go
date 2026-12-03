package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// The reasons a difference may be listed as known.
const (
	// reasonAWSDocumented: gostack follows AWS and LocalStack does not. The
	// entry names the document in Document.
	reasonAWSDocumented = "aws-documented"
	// reasonLocalStackCrash: LocalStack answers a crash (a 500) or a stuck
	// state, which gostack does not copy (docs/architecture.md, "Parity oracle").
	reasonLocalStackCrash = "localstack-crash"
	// reasonLocalStackDefect: LocalStack answers with a wrong detail, such as
	// a message naming another resource than the one the request names. The
	// entry's note names the defect.
	reasonLocalStackDefect = "localstack-defect"
	// reasonLocalStackFlaky: LocalStack lists the same members in an order
	// that changes from one LocalStack process to the next. Only a pattern
	// entry carries it.
	reasonLocalStackFlaky = "localstack-flaky"
	// reasonLocalStackUnverified: LocalStack names another of the refusals a
	// request earns, in an order no AWS document gives and a bounded probe of
	// the image did not settle. Only a call entry carries it, and both its
	// pins are error answers, so a change in either side's refusal is a new
	// difference. The entry's note names the case and the probe.
	reasonLocalStackUnverified = "localstack-unverified"
	// reasonUnbuilt: gostack does not implement the operation or option yet.
	reasonUnbuilt = "unbuilt"
)

// pinHashLen is how many hex digits of the answer's hash a pin keeps.
const pinHashLen = 12

// absent is a header or member entry's value for a header or member the side
// did not send; present is a member entry's value for one it sent, whatever
// its value.
const (
	absent  = "absent"
	present = "present"
)

// Paths a difference names for a header and for an error message.
const (
	headerPath      = ".Wire.Headers."
	errorMessage    = ".Error.Message"
	wireMessage     = ".Wire.Body.message"
	wireMessageCaps = ".Wire.Body.Message"
	wireMessageXML  = ".Wire.Body." + xmlErrorPath + ".Message"
)

// Known is one entry of known/<service>.yaml, in one of four forms.
//
// A call entry (ID) lists one call, by ID, whose answers differ. Op, A and B
// pin it to the call's operation and to each side's whole answer, so a
// changed answer on either side, or a call that moved to another position, is
// a new difference.
//
// A header entry (Header) lists one response header that differs on every
// call of the service that sends it. A and B pin each side's value, absent
// for a header the side does not send. It covers that header only.
//
// A member entry (Member) lists one member of one operation's answer that
// differs on every call of that operation: Output.<path> for an output
// member, or Error.Code for the error code. A and B pin each side's value:
// absent, present (sent, any value) or the value itself. It covers that
// member, below it, and the same member on the wire (Wire.Body.<path>, or
// Wire.Body.__type for Error.Code), each only where the side's value there
// matches its pin. A path through a list names no index and covers the member
// in each element, pinned element by element.
//
// A pattern entry (Pattern), reason localstack-flaky, covers a call of a case
// under Cases (and of Op, when set) whose only difference is its error
// message: the pattern's one capture group is what LocalStack fills with the
// same members in a varying order, and both sides' messages match, are equal
// outside the group, and hold the same comma-separated members inside it.
type Known struct {
	ID       string `json:"id,omitempty"       yaml:"id,omitempty"`
	Header   string `json:"header,omitempty"   yaml:"header,omitempty"`
	Member   string `json:"member,omitempty"   yaml:"member,omitempty"`
	Pattern  string `json:"pattern,omitempty"  yaml:"pattern,omitempty"`
	Cases    string `json:"cases,omitempty"    yaml:"cases,omitempty"`
	Op       string `json:"op,omitempty"       yaml:"op,omitempty"`
	A        string `json:"a,omitempty"        yaml:"a,omitempty"`
	B        string `json:"b,omitempty"        yaml:"b,omitempty"`
	Reason   string `json:"reason"             yaml:"reason"`
	Document string `json:"document,omitempty" yaml:"document,omitempty"`
	Note     string `json:"note,omitempty"     yaml:"note,omitempty"`

	// service is the file the entry came from; re is Pattern compiled.
	service string
	re      *regexp.Regexp
}

// name identifies an entry in the report.
func (k *Known) name() string {
	switch {
	case k.Header != "":
		return k.service + " header " + k.Header
	case k.Member != "":
		return k.service + " " + k.Op + " member " + k.Member
	case k.Pattern != "":
		return k.Cases + " message " + k.Pattern
	default:
		return k.ID
	}
}

// knownList is the known differences of a run's services: call entries by
// ID, and the header and pattern entries that cover many calls.
type knownList struct {
	calls  map[string]*Known
	shared []*Known
}

// pinOf names an answer for a known entry: its outcome (ok or the error
// code) and a hash of the whole normalized answer, wire included.
func pinOf(a *Answer) string {
	if a == nil {
		return "none"
	}

	sum := sha256.Sum256([]byte(canonical(a)))

	return outcome(a) + " " + hex.EncodeToString(sum[:])[:pinHashLen]
}

// loadKnown reads the known differences of the services from dir. A service
// without a file has none.
func loadKnown(dir string, services []string) (*knownList, error) {
	known := &knownList{calls: map[string]*Known{}}

	for _, svc := range services {
		path := filepath.Join(dir, svc+".yaml")

		data, err := os.ReadFile(path) //nolint:gosec // the path is the harness's own flag
		if errors.Is(err, os.ErrNotExist) {
			continue
		}

		if err != nil {
			return nil, fmt.Errorf("read known differences: %w", err)
		}

		entries, err := parseKnown(svc, data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}

		for _, e := range entries {
			if e.ID == "" {
				known.shared = append(known.shared, e)

				continue
			}

			if _, dup := known.calls[e.ID]; dup {
				return nil, fmt.Errorf("%s: %s is listed twice", path, e.ID)
			}

			known.calls[e.ID] = e
		}
	}

	return known, nil
}

// parseKnown decodes and checks one service's entries.
func parseKnown(svc string, data []byte) ([]*Known, error) {
	var entries []*Known

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)

	err := dec.Decode(&entries)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("decode: %w", err)
	}

	for _, e := range entries {
		e.service = svc

		err := checkKnown(e)
		if err != nil {
			return nil, fmt.Errorf("entry %s: %w", e.name(), err)
		}
	}

	return entries, nil
}

var errKnownEntry = errors.New("invalid known entry")

var reasons = []string{
	reasonAWSDocumented, reasonLocalStackCrash, reasonLocalStackDefect, reasonLocalStackFlaky,
	reasonLocalStackUnverified, reasonUnbuilt,
}

// checkKnown checks one entry's form and reason, and compiles its pattern.
func checkKnown(e *Known) error {
	forms := 0

	for _, f := range []string{e.ID, e.Header, e.Member, e.Pattern} {
		if f != "" {
			forms++
		}
	}

	switch {
	case forms != 1:
		return fmt.Errorf("%w: set exactly one of id, header, member and pattern", errKnownEntry)
	case e.Reason == reasonAWSDocumented && e.Document == "":
		return fmt.Errorf("%w: reason %s needs a document", errKnownEntry, e.Reason)
	case !slices.Contains(reasons, e.Reason):
		return fmt.Errorf("%w: reason %q is not one of %s", errKnownEntry, e.Reason, strings.Join(reasons, ", "))
	case e.Reason == reasonLocalStackUnverified && e.Note == "":
		return fmt.Errorf("%w: reason %s needs a note naming the case and the probe", errKnownEntry, e.Reason)
	case e.Reason == reasonLocalStackDefect && e.Note == "":
		return fmt.Errorf("%w: reason %s needs a note naming the defect", errKnownEntry, e.Reason)
	case e.Reason == reasonLocalStackFlaky && e.Pattern == "":
		return fmt.Errorf("%w: reason %s goes with a pattern entry", errKnownEntry, reasonLocalStackFlaky)
	case e.Pattern != "" && e.Reason != reasonLocalStackFlaky:
		return fmt.Errorf("%w: a pattern entry's reason is %s", errKnownEntry, reasonLocalStackFlaky)
	case e.Reason == reasonLocalStackUnverified && e.ID == "":
		return fmt.Errorf("%w: reason %s goes with a call entry, which pins both refusals", errKnownEntry,
			reasonLocalStackUnverified)
	}

	switch {
	case e.ID != "":
		return checkCallEntry(e)
	case e.Header != "":
		return checkHeaderEntry(e)
	case e.Member != "":
		return checkMemberEntry(e)
	default:
		return checkPatternEntry(e)
	}
}

func checkCallEntry(e *Known) error {
	switch {
	case !strings.Contains(e.ID, "#"):
		return fmt.Errorf("%w: id must be <case>#<call>", errKnownEntry)
	case e.Op == "" || e.A == "" || e.B == "":
		return fmt.Errorf("%w: op, a and b must pin the call (the report prints all three)", errKnownEntry)
	case e.Cases != "":
		return fmt.Errorf("%w: a call entry takes no cases", errKnownEntry)
	case e.Reason == reasonLocalStackUnverified && (!refusedPin(e.A) || !refusedPin(e.B)):
		return fmt.Errorf("%w: reason %s lists a call both sides refuse; a %q, b %q", errKnownEntry,
			reasonLocalStackUnverified, e.A, e.B)
	}

	return nil
}

// refusedPin reports whether a call entry's pin is an error answer: an error
// code and a hash, as pinOf writes them.
func refusedPin(pin string) bool {
	code, hash, ok := strings.Cut(pin, " ")

	return ok && code != "" && code != "ok" && code != "none" && hash != "" && !strings.Contains(hash, " ")
}

func checkHeaderEntry(e *Known) error {
	switch {
	case e.A == "" || e.B == "":
		return fmt.Errorf("%w: a and b must pin each side's value (%s when not sent)", errKnownEntry, absent)
	case e.A == e.B:
		return fmt.Errorf("%w: a and b are the same value", errKnownEntry)
	case e.Op != "" || e.Cases != "":
		return fmt.Errorf("%w: a header entry covers every call of the service; it takes no op or cases", errKnownEntry)
	}

	return nil
}

// Where a member entry's member is read from.
const (
	outputRoot = "Output."
	errorCode  = "Error.Code"
)

func checkMemberEntry(e *Known) error {
	switch {
	case e.Member != errorCode && (!strings.HasPrefix(e.Member, outputRoot) || e.Member == outputRoot):
		return fmt.Errorf("%w: member must be %s<path> or %s", errKnownEntry, outputRoot, errorCode)
	case strings.ContainsAny(e.Member, "[]: "):
		return fmt.Errorf("%w: member is a path of member names, with no index", errKnownEntry)
	case e.Op == "":
		return fmt.Errorf("%w: a member entry names the operation it covers", errKnownEntry)
	case e.A == "" || e.B == "":
		return fmt.Errorf("%w: a and b must pin each side's value (%s, %s or the value)", errKnownEntry, absent, present)
	case e.A == e.B:
		return fmt.Errorf("%w: a and b are the same value", errKnownEntry)
	case e.Cases != "":
		return fmt.Errorf("%w: a member entry covers every call of its operation; it takes no cases", errKnownEntry)
	}

	return nil
}

func checkPatternEntry(e *Known) error {
	re, err := regexp.Compile(e.Pattern)

	switch {
	case err != nil:
		return fmt.Errorf("%w: %w", errKnownEntry, err)
	case !strings.HasPrefix(e.Cases, e.service+"/"):
		return fmt.Errorf("%w: cases must name a case prefix of %s", errKnownEntry, e.service)
	case re.NumSubexp() != 1:
		return fmt.Errorf("%w: the pattern needs exactly one capture group, the members that vary", errKnownEntry)
	case e.A != "" || e.B != "":
		return fmt.Errorf("%w: a pattern entry takes no a or b", errKnownEntry)
	}

	e.re = re

	return nil
}

// cover moves the paths of d that a header or pattern entry covers from
// d.Paths to d.Covered, and marks those entries hit.
func (l *knownList) cover(d *Difference, hits map[*Known]bool) {
	if d.A == nil || d.B == nil {
		return
	}

	var rest []string

	var trees [2]any

	for _, p := range d.Paths {
		k := l.header(d, p)
		if k == nil {
			k = l.member(d, p, &trees)
		}

		if k == nil {
			rest = append(rest, p)

			continue
		}

		hits[k] = true
		d.Covered = append(d.Covered, fmt.Sprintf("%s (%s)", p, k.Reason))
	}

	d.Paths = rest

	k := l.pattern(d)
	if k == nil {
		return
	}

	hits[k] = true

	for _, p := range d.Paths {
		d.Covered = append(d.Covered, fmt.Sprintf("%s (%s)", p, k.Reason))
	}

	d.Paths = nil
}

// header is the header entry that covers path p of d, if any.
func (l *knownList) header(d *Difference, p string) *Known {
	rest, ok := strings.CutPrefix(p, headerPath)
	if !ok {
		return nil
	}

	name, _, _ := strings.Cut(rest, ":")

	for _, k := range l.shared {
		if k.Header == name && strings.HasPrefix(d.Case, k.service+"/") &&
			headerValue(d.A, name) == k.A && headerValue(d.B, name) == k.B {
			return k
		}
	}

	return nil
}

// member is the member entry that covers path p of d, if any. trees holds
// each side's answer as a tree, built on first use.
func (l *knownList) member(d *Difference, p string, trees *[2]any) *Known {
	base, _, _ := strings.Cut(p, ": ")

	for _, k := range l.shared {
		if k.Member == "" || k.Op != d.Op || !strings.HasPrefix(d.Case, k.service+"/") {
			continue
		}

		// The views follow the rules of the service the call went to, which
		// in an SNS case may be SQS.
		for _, view := range memberViews(rulesOf(cmp.Or(d.Service, k.service)), k.Op, k.Member) {
			at, ok := indexedAt(base, view)
			if !ok {
				continue
			}

			if trees[0] == nil {
				trees[0], trees[1] = toTree(*d.A), toTree(*d.B)
			}

			if pinned(trees[0], at, k.A) && pinned(trees[1], at, k.B) {
				return k
			}
		}
	}

	return nil
}

// indexedAt answers where in path, a difference's path with its list indices,
// the member view names lies: the start of path whose member names, indices
// dropped, are view's, with the indices of the lists on the way and none on
// the member itself. A member entry names a member below a list without an
// index, and covers it in every element. ok is false when path does not lie
// at or below view.
func indexedAt(path, view string) (string, bool) {
	segments := strings.Split(strings.TrimPrefix(path, "."), ".")
	names := strings.Split(strings.TrimPrefix(view, "."), ".")

	if len(segments) < len(names) {
		return "", false
	}

	for i, name := range names {
		bare, _, _ := strings.Cut(segments[i], "[")
		if bare != name {
			return "", false
		}
	}

	names[len(names)-1], _, _ = strings.Cut(segments[len(names)-1], "[")

	for i := range len(names) - 1 {
		names[i] = segments[i]
	}

	return "." + strings.Join(names, "."), true
}

// memberViews are the paths, as a difference names them, at which a member
// entry's member is found: decoded, and on the wire, in a JSON body and in a
// query protocol XML body (resultPath(op) by the member's wire name, or
// ErrorResponse.Error).
func memberViews(sr *serviceRules, op, member string) []string {
	if member == errorCode {
		return []string{"." + errorCode, ".Wire.Body.__type", ".Wire.Body." + xmlErrorPath + ".Code"}
	}

	rest := strings.TrimPrefix(member, outputRoot)

	return []string{"." + member, ".Wire.Body." + rest, ".Wire.Body." + resultPath(op) + "." + sr.wireName(op, rest)}
}

// pinned reports whether the value at path in tree matches pin.
func pinned(tree any, path, pin string) bool {
	v, ok := lookup(tree, path)

	switch pin {
	case absent:
		return !ok
	case present:
		return ok
	default:
		return ok && fmt.Sprint(v) == pin
	}
}

// lookup follows a dotted path of member names from tree, each name followed
// by the indices of any lists it holds ("Parameters[0]"). ok is false when a
// member on the way is missing, null or not an object, or an index is not in
// its list.
func lookup(tree any, path string) (any, bool) {
	v := tree

	for segment := range strings.SplitSeq(strings.TrimPrefix(path, "."), ".") {
		name, indices, _ := strings.Cut(segment, "[")

		m, isMap := v.(map[string]any)
		if !isMap {
			return nil, false
		}

		v = m[name]

		for index := range strings.SplitSeq(indices, "[") {
			if index == "" {
				continue
			}

			list, isList := v.([]any)
			i, err := strconv.Atoi(strings.TrimSuffix(index, "]"))

			if !isList || err != nil || i < 0 || i >= len(list) {
				return nil, false
			}

			v = list[i]
		}
	}

	return v, v != nil
}

func headerValue(a *Answer, name string) string {
	if a.Wire == nil {
		return absent
	}

	v, ok := a.Wire.Headers[name]
	if !ok {
		return absent
	}

	return fmt.Sprint(v)
}

// pattern is the pattern entry that covers what is left of d, if any: d
// differs only in its error message, decoded or on the wire, and in each
// differing message an entry's group holds the same members in another order.
func (l *knownList) pattern(d *Difference) *Known {
	if len(d.Paths) == 0 || d.A.Error == nil || d.B.Error == nil {
		return nil
	}

	pairs := make([][2]string, 0, len(d.Paths))

	for _, p := range d.Paths {
		a, b, ok := messages(d, p)
		if !ok {
			return nil
		}

		pairs = append(pairs, [2]string{a, b})
	}

	for _, k := range l.shared {
		if k.re == nil || !strings.HasPrefix(d.Case, k.Cases) || (k.Op != "" && k.Op != d.Op) {
			continue
		}

		if !slices.ContainsFunc(pairs, func(m [2]string) bool { return !sameMembers(k.re, m[0], m[1]) }) {
			return k
		}
	}

	return nil
}

// messages returns both sides' message at path p of d: the decoded error's,
// or the wire body's message member, JSON or XML. ok is false for any other
// path, or for a wire message that is missing or not a string.
func messages(d *Difference, p string) (a, b string, ok bool) {
	switch p {
	case errorMessage:
		return d.A.Error.Message, d.B.Error.Message, true
	case wireMessage, wireMessageCaps, wireMessageXML:
		key := strings.TrimPrefix(p, ".Wire.Body.")
		a, okA := wireString(d.A, key)
		b, okB := wireString(d.B, key)

		return a, b, okA && okB
	default:
		return "", "", false
	}
}

func wireString(a *Answer, key string) (string, bool) {
	if a.Wire == nil {
		return "", false
	}

	v, ok := lookup(a.Wire.Body, key)
	if !ok {
		return "", false
	}

	s, ok := v.(string)

	return s, ok
}

// sameMembers reports whether re matches a and b, which are equal outside its
// group, and whose groups hold the same comma-separated members.
func sameMembers(re *regexp.Regexp, a, b string) bool {
	ma, mb := re.FindStringSubmatchIndex(a), re.FindStringSubmatchIndex(b)
	if ma == nil || mb == nil || ma[2] < 0 || mb[2] < 0 {
		return false
	}

	if a[:ma[2]] != b[:mb[2]] || a[ma[3]:] != b[mb[3]:] {
		return false
	}

	members := func(s string) []string {
		xs := strings.Split(s, ",")
		for i := range xs {
			xs[i] = strings.TrimSpace(xs[i])
		}

		slices.Sort(xs)

		return xs
	}

	return slices.Equal(members(a[ma[2]:ma[3]]), members(b[mb[2]:mb[3]]))
}

// staleEntry is a known entry that covers nothing in a run, and why.
type staleEntry struct {
	*Known

	Why string `json:"why"`
}

// verdict sorts a run's differences against the known list. New holds the
// differences with a path no entry covers; Known those fully covered; Stale
// the entries that could have covered a difference in this run and did not.
// Idle holds the header and pattern entries that covered nothing in a run
// over part of the corpus, which says nothing about whether they still hold.
type verdict struct {
	New   []*Difference
	Known []*Difference
	Stale []*staleEntry
	Idle  []*staleEntry
	// succeeded is the run's runInfo.Succeeded.
	succeeded map[string]int
}

func (v *verdict) failed() bool { return len(v.New) > 0 || len(v.Stale) > 0 }

// judge sorts diffs against known. Header and pattern entries go first; a
// call entry covers what they leave, so a call that now differs only in a
// covered header leaves its call entry stale.
func judge(diffs []Difference, known *knownList, ran map[string]bool) *verdict {
	v := &verdict{}
	seen := map[string]string{}
	hits := map[*Known]bool{}

	for i := range diffs {
		d := &diffs[i]

		known.cover(d, hits)

		if len(d.Paths) == 0 {
			v.Known = append(v.Known, d)

			continue
		}

		k, ok := known.calls[d.ID]
		switch {
		case ok && k.Op == d.Op && k.A == d.PinA && k.B == d.PinB:
			d.Known = k
			seen[d.ID] = ""
			v.Known = append(v.Known, d)

			continue
		case ok:
			d.Mismatch = k
			seen[d.ID] = fmt.Sprintf("the call is now %s with a %q and b %q, the entry pins %s with a %q and b %q",
				d.Op, d.PinA, d.PinB, k.Op, k.A, k.B)
		default:
		}

		v.New = append(v.New, d)
	}

	for id, k := range known.calls {
		caseName, _, _ := strings.Cut(id, "#")
		why, matched := seen[id]

		switch {
		case !ran[caseName]:
		case !matched:
			v.Stale = append(v.Stale, &staleEntry{Known: k, Why: "no longer differs"})
		case why != "":
			v.Stale = append(v.Stale, &staleEntry{Known: k, Why: why})
		default:
		}
	}

	for _, k := range known.shared {
		prefix := k.Cases
		if k.Header != "" || k.Member != "" {
			prefix = k.service + "/"
		}

		if !hits[k] && ranUnder(ran, prefix) {
			v.Stale = append(v.Stale, &staleEntry{Known: k, Why: "no call in the run differs in what it covers"})
		}
	}

	return v
}

// partial marks v as the verdict of a run over part of the corpus: a header or
// pattern entry that covered nothing there is idle, not stale. A call entry
// stays stale, since its own case ran.
func (v *verdict) partial() {
	stale := v.Stale[:0]

	for _, e := range v.Stale {
		if e.ID == "" {
			v.Idle = append(v.Idle, e)
		} else {
			stale = append(stale, e)
		}
	}

	v.Stale = stale
}

// ranUnder reports whether a case whose name starts with prefix ran.
func ranUnder(ran map[string]bool, prefix string) bool {
	for name := range ran {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}

	return false
}
