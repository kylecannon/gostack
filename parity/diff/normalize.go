package main

import (
	"encoding/base64"
	"encoding/json/v2"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The normalization machinery is in this file; each service's rules are in
// its own <svc>.go, registered with the service (service.go). A normalized value
// is replaced by a placeholder, or put in a fixed order, before the two sides
// are compared, so its content is not being checked: only its presence is. A
// few rules replace only part of a value (an ARN's random tail) or rewrite it
// to a canonical form (a JSON document in a string), and say which part is
// compared. Keep the list small; each rule names why the value cannot match
// across two independent servers.
//
// Two choices apply to every service. A time.Time in a decoded SDK value
// becomes "<timestamp>", since it is the clock at the call; no request or item
// carries one, so nothing else is masked. A wire body's numbers compare as
// values, so 1.0 and 1 are the same JSON number, as every SDK reads them.

// normalized is what a normalized value becomes.
const normalized = "<normalized>"

// serviceRules is one service's normalization.
type serviceRules struct {
	// fields rewrite the value at a member path of a request, a decoded
	// answer, a wire body or an error's members.
	fields []rule
	// sets, when set, sorts the members of a set attribute value
	// ({"SS"|"NS"|"BS": [...]}), and says why.
	sets string
	// headers are the response headers compared; any other header is not.
	headers []header
	// message rewrites an error message before it is compared, for a service
	// whose messages embed generated ids, by the session's labels; nil
	// compares it as sent. messageWhy says why.
	message    func(l labels, msg string) string
	messageWhy string
	// created, when set, names the resources a call created from the call's
	// raw answer: each id, and the noun its label uses. The session labels
	// each id by the call (Session.label), so a rule can tell two created
	// resources apart without comparing their random ids, and can tell that
	// another service's answer names the same one (an SQS message carrying
	// the MessageId a Publish answered).
	created func(op string, out any) []createdID
	// wire names, by operation, the members of a query protocol result whose
	// XML element is not the decoded member's name: SNS's model names some
	// members in lower case (<nextToken>, <isOptedOut>), and the SDK decodes
	// them to NextToken and IsOptedOut. The result rules, the empty list
	// shaping and the known member entries all read it through wireName and
	// decodedName.
	wire map[string]map[string]string
}

// rule rewrites the values at paths. A path is the member names from the root
// of a request, answer or body, joined by dots: a list's elements sit at the
// list's own path, in an XML body too, where a list's <member> wrapper is
// folded into the list (xml.go). A segment is a path.Match pattern, and **
// matches any number of segments. members are anchored member paths of a
// result (resultRule). ops, when set, limits the rule to those operations.
// A rule has apply, or labelled when it reads the session's labels.
type rule struct {
	ops      []string
	paths    []string
	members  []string
	why      string
	apply    func(v any) any
	labelled func(l labels, v any) any
}

// labels maps each id a session's calls created to its label, "<noun@#N>"
// where N is the creating call's index in the case, as callID numbers it.
// Both sides make the same calls in the same order, so the same label names
// the resource each side created at that call, and a later answer naming the
// other side's other resource differs. An id no call of the session created
// has no label.
type labels map[string]string

// createdID is one resource a call created: its id and its label's noun.
type createdID struct {
	id   string
	noun string
}

// labelled writes v, a string, as its label when a call of the session
// created it, and as normalized otherwise.
func labelled(l labels, v any) any {
	s, ok := v.(string)
	if !ok {
		return normalized
	}

	if label, ok := l[s]; ok {
		return label
	}

	return normalized
}

// labelOf is the label of the resource call index created, as a noun.
func labelOf(noun string, index int) string { return "<" + noun + "@#" + strconv.Itoa(index) + ">" }

// header is a response header the wire comparison reads. A normalized header
// is checked for presence only.
type header struct {
	name      string
	normalize bool
	why       string
}

// The headers every service compares: its Content-Type as sent, and its
// request id for presence only.
var (
	contentTypeHeader = header{name: "Content-Type", why: "compared"}
	requestIDHeader   = header{name: "X-Amzn-Requestid", normalize: true, why: "a random id per request"}
)

// memberNextToken is the continuation member of a paged answer.
const memberNextToken = "NextToken"

// resultRule is a rule for members of ops' requests and answers, anchored to
// the root: a member path names it in a request and a decoded answer, and
// under resultPath(op) in each op's query protocol XML body, by its wire name.
// A value of the same name anywhere else, such as a user's attribute, is
// compared.
func resultRule(ops, members []string, apply func(any) any, why string) rule {
	return rule{ops: ops, members: members, apply: apply, why: why}
}

// resultPath is where a query protocol XML body holds op's result:
// <Op>Response.<Op>Result. A path below it is the decoded answer's path, by
// each member's wire name.
func resultPath(op string) string { return op + "Response." + op + "Result" }

// wireName is the dotted member path m of op's result as the XML body names
// it: its first member by its wire name, the rest as decoded.
func (sr *serviceRules) wireName(op, m string) string {
	first, rest, nested := strings.Cut(m, ".")

	if sr != nil {
		if w, ok := sr.wire[op][first]; ok {
			first = w
		}
	}

	if nested {
		return first + "." + rest
	}

	return first
}

// decodedName is the decoded member an element of op's XML result names.
func (sr *serviceRules) decodedName(op, element string) string {
	if sr != nil {
		for m, w := range sr.wire[op] {
			if w == element {
				return m
			}
		}
	}

	return element
}

// arnTail replaces what follows the last sep in an ARN, the random id a
// subscription or platform endpoint ARN ends with. Any other value, such as
// SNS's "pending confirmation", is compared as sent.
func arnTail(sep string) func(any) any {
	return func(v any) any {
		s, ok := v.(string)
		if !ok || !strings.HasPrefix(s, "arn:") {
			return v
		}

		if i := strings.LastIndex(s, sep); i >= 0 {
			return s[:i+len(sep)] + normalized
		}

		return s
	}
}

// canonicalJSON rewrites a string that holds a JSON document as that
// document in canonical form: members sorted, no spacing. Any other value is
// compared as sent.
func canonicalJSON(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}

	var doc any

	err := json.Unmarshal([]byte(s), &doc)
	if err != nil {
		return v
	}

	return canonical(doc)
}

// replace normalizes any present value.
func replace(any) any { return normalized }

// byteCount replaces random bytes, a base64 string in a decoded answer and in
// a wire body alike, with their length: "<N bytes>". The bytes are not
// compared; how many there are is.
func byteCount(v any) any {
	s, ok := v.(string)
	if !ok {
		return normalized
	}

	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return normalized
	}

	return "<" + strconv.Itoa(len(raw)) + " bytes>"
}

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

// sortList orders a list by each element's JSON.
func sortList(v any) any {
	xs, ok := v.([]any)
	if !ok {
		return v
	}

	slices.SortFunc(xs, func(a, b any) int { return strings.Compare(canonical(a), canonical(b)) })

	return xs
}

// normalize applies the rules of service and op to a tree in place and
// returns it, with no labels. The tree's root is a request, a decoded answer,
// a wire body or an error's members.
func normalize(service, op string, v any) any {
	return rulesOf(service).walk(nil, op, nil, v)
}

// normalize applies svc's rules with the session's labels, and marks them
// applied.
func (s *Session) normalize(svc, op string, v any) any {
	if s.applied == nil {
		s.applied = map[string]bool{}
	}

	s.applied[svc] = true

	return rulesOf(svc).walk(s.labels, op, nil, v)
}

func (sr *serviceRules) walk(l labels, op string, at []string, v any) any {
	switch x := v.(type) {
	case time.Time:
		return "<timestamp>"
	case map[string]any:
		for k, child := range x {
			p := slices.Concat(at, []string{k})
			x[k] = sr.apply(l, op, p, sr.walk(l, op, p, child))
		}

		if sr != nil && sr.sets != "" {
			sortSet(x)
		}

		return x
	case []any:
		for i, child := range x {
			x[i] = sr.walk(l, op, at, child)
		}

		return x
	default:
		return v
	}
}

// apply runs the first rule whose paths match at.
func (sr *serviceRules) apply(l labels, op string, at []string, v any) any {
	if sr == nil {
		return v
	}

	for _, r := range sr.fields {
		if len(r.ops) > 0 && !slices.Contains(r.ops, op) {
			continue
		}

		if r.matches(sr, op, at) {
			return r.run(l, v)
		}
	}

	return v
}

// matches reports whether one of the rule's paths or members names at.
func (r *rule) matches(sr *serviceRules, op string, at []string) bool {
	for _, p := range r.paths {
		if matchPath(strings.Split(p, "."), at) {
			return true
		}
	}

	for _, m := range r.members {
		if matchPath(strings.Split(m, "."), at) ||
			matchPath(strings.Split(resultPath(op)+"."+sr.wireName(op, m), "."), at) {
			return true
		}
	}

	return false
}

// shown is every path the rule names, as the report lists it: its paths, its
// members, and each member under each op's query protocol XML result by its
// wire name.
func (r *rule) shown(sr *serviceRules) []string {
	out := slices.Concat(r.paths, r.members)

	for _, op := range r.ops {
		for _, m := range r.members {
			out = append(out, resultPath(op)+"."+sr.wireName(op, m))
		}
	}

	return out
}

// run rewrites v with the rule's labelled function when it has one.
func (r *rule) run(l labels, v any) any {
	if r.labelled != nil {
		return r.labelled(l, v)
	}

	return r.apply(v)
}

// matchPath reports whether the segments of a pattern match a path.
func matchPath(pattern, at []string) bool {
	if len(pattern) == 0 {
		return len(at) == 0
	}

	if pattern[0] == "**" {
		for i := range len(at) + 1 {
			if matchPath(pattern[1:], at[i:]) {
				return true
			}
		}

		return false
	}

	if len(at) == 0 {
		return false
	}

	ok, err := path.Match(pattern[0], at[0])

	return err == nil && ok && matchPath(pattern[1:], at[1:])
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

// normalizeMessage applies the service's message rewrite with labels l.
func normalizeMessage(service string, l labels, msg string) string {
	sr := rulesOf(service)
	if sr == nil || sr.message == nil {
		return msg
	}

	return sr.message(l, msg)
}
