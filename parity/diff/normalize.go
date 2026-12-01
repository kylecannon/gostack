package main

import (
	"encoding/json/v2"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Every normalization the harness applies is in this file. A normalized value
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
	// whose messages embed generated ids; nil compares it as sent. messageWhy
	// says why.
	message    func(string) string
	messageWhy string
}

// rule rewrites the values at paths. A path is the member names from the root
// of a request, answer or body, joined by dots: a list's elements sit at the
// list's own path, in an XML body too, where a list's <member> wrapper is
// folded into the list (xml.go). A segment is a path.Match pattern, and **
// matches any number of segments. ops, when set, limits the rule to those
// operations.
type rule struct {
	ops   []string
	paths []string
	why   string
	apply func(v any) any
}

// header is a response header the wire comparison reads. A normalized header
// is checked for presence only.
type header struct {
	name      string
	normalize bool
	why       string
}

// rulesByService holds each service's rules. A service with no entry has
// none: every value is compared as sent.
var rulesByService = map[string]*serviceRules{
	serviceDynamoDB: {
		fields: []rule{
			{
				paths: []string{"Table.TableId", "TableDescription.TableId"}, apply: replace,
				why: "a random UUID chosen at CreateTable",
			},
			{
				paths: []string{"Table.**.*DateTime", "TableDescription.**.*DateTime"}, apply: replace,
				why: "the clock at the call, which a wire body carries as a number",
			},
			{
				paths: []string{"Table.LatestStreamLabel", "TableDescription.LatestStreamLabel"}, apply: replace,
				why: "the stream's creation time",
			},
			{
				paths: []string{"Table.LatestStreamArn", "TableDescription.LatestStreamArn"}, apply: streamLabel,
				why: "ends with the stream label, the stream's creation time; the rest of the ARN is checked",
			},
			{
				ops: []string{"ExecuteStatement", "ListTagsOfResource"}, paths: []string{memberNextToken}, apply: replace,
				why: "an opaque continuation token; each server encodes its own",
			},
			{
				ops: []string{"BatchGetItem"}, paths: []string{"Responses.*"}, apply: sortList,
				why: "BatchGetItem documents no order for the items it returns. " +
					"Query, Scan and ExecuteStatement order is compared: sorting cannot fix which items a page holds",
			},
		},
		sets: "DynamoDB documents a set as unordered, and each server keeps its own order",
		headers: []header{
			{name: "Content-Type", why: "compared"},
			{name: "X-Amzn-Requestid", normalize: true, why: "a random id per request"},
			{
				name: "X-Amz-Crc32", normalize: true,
				why: "the CRC32 of the body, which carries normalized values, so it cannot match across servers",
			},
		},
	},
	serviceSNS: {
		fields: []rule{
			{
				paths: []string{"*Response.ResponseMetadata.RequestId", "ErrorResponse.RequestId"}, apply: replace,
				why: "a random id per request, in the XML body",
			},
			resultRule([]string{opPublish}, []string{"MessageId"}, replace, "a random UUID per message"),
			resultRule([]string{opPublishBatch}, []string{"Successful.MessageId"}, replace, "a random UUID per message"),
			resultRule([]string{opPublish}, []string{"SequenceNumber"}, replace, whySequence),
			resultRule([]string{opPublishBatch}, []string{"Successful.SequenceNumber"}, replace, whySequence),
			resultRule([]string{
				"Subscribe", "ConfirmSubscription", "Unsubscribe", opGetSubAttributes, "SetSubscriptionAttributes",
			}, []string{"SubscriptionArn"}, arnTail(":"), whySubscriptionARN),
			resultRule([]string{"ListSubscriptions", "ListSubscriptionsByTopic"}, []string{"Subscriptions.SubscriptionArn"},
				arnTail(":"), whySubscriptionARN),
			resultRule([]string{opGetSubAttributes}, []string{"Attributes.SubscriptionArn"},
				arnTail(":"), whySubscriptionARN),
			resultRule([]string{"CreatePlatformEndpoint", "GetEndpointAttributes", "SetEndpointAttributes", "DeleteEndpoint"},
				[]string{"EndpointArn"}, arnTail("/"), whyEndpointARN),
			resultRule([]string{"ListEndpointsByPlatformApplication"}, []string{"Endpoints.EndpointArn"},
				arnTail("/"), whyEndpointARN),
			resultRule([]string{opPublish}, []string{"TargetArn"}, arnTail("/"),
				"a platform endpoint ARN, which "+whyEndpointARN+"; a topic ARN has no '/' and is compared whole"),
			resultRule([]string{
				"ListTopics", "ListSubscriptions", "ListSubscriptionsByTopic", "ListPlatformApplications",
				"ListEndpointsByPlatformApplication",
			}, []string{memberNextToken}, replace, whyContinuation),
			resultRule([]string{"ListPhoneNumbersOptedOut"}, []string{memberNextToken, "nextToken"}, replace,
				whyContinuation+"; the XML body names it nextToken"),
			resultRule([]string{"GetTopicAttributes", opGetSubAttributes}, []string{"Attributes.*Policy"},
				canonicalJSON, "a JSON document in a string, compared as its value: LocalStack writes Python's "+
					"json.dumps spacing and member order, and AWS documents neither"),
		},
		headers: []header{
			{name: "Content-Type", why: "compared"},
			{name: "X-Amzn-Requestid", normalize: true, why: "a random id per request"},
		},
		message: snsMessage,
		messageWhy: "the random UUID a subscription or platform endpoint ARN ends with is replaced; " +
			"the rest of the message is compared",
	},
}

// The reasons the SNS rules share.
const (
	whySequence        = "a per-process counter that concurrent cases draw from in any order"
	whySubscriptionARN = "ends with a random UUID chosen at Subscribe; the topic part is checked"
	whyEndpointARN     = "ends with a random UUID chosen at CreatePlatformEndpoint; the application part is checked"
	whyContinuation    = "an opaque continuation token; each server encodes its own"
)

// memberNextToken is the continuation member of a paged answer.
const memberNextToken = "NextToken"

// resultRule is a rule for members of ops' requests and answers, anchored to
// the root: a member path names it in a request and a decoded answer, and
// under <Op>Response.<Op>Result in each op's query protocol XML body. A value
// of the same name anywhere else, such as a user's attribute, is compared.
func resultRule(ops, members []string, apply func(any) any, why string) rule {
	paths := slices.Clone(members)

	for _, op := range ops {
		for _, m := range members {
			paths = append(paths, op+"Response."+op+"Result."+m)
		}
	}

	return rule{ops: ops, paths: paths, apply: apply, why: why}
}

// snsARNTail is the random UUID an SNS subscription or platform endpoint ARN
// ends with, after the topic or application part.
var snsARNTail = regexp.MustCompile(
	`(arn:aws:sns:[^\s"']*[:/])[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// snsMessage replaces the random tail of each subscription or endpoint ARN an
// error message names ("Endpoint <arn> already exists ..."), as the ARN rules
// do in a member; the rest of the message is compared.
func snsMessage(msg string) string { return snsARNTail.ReplaceAllString(msg, "${1}"+normalized) }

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
// returns it. The tree's root is a request, a decoded answer, a wire body or
// an error's members.
func normalize(service, op string, v any) any {
	return rulesByService[service].walk(op, nil, v)
}

func (sr *serviceRules) walk(op string, at []string, v any) any {
	switch x := v.(type) {
	case time.Time:
		return "<timestamp>"
	case map[string]any:
		for k, child := range x {
			p := slices.Concat(at, []string{k})
			x[k] = sr.apply(op, p, sr.walk(op, p, child))
		}

		if sr != nil && sr.sets != "" {
			sortSet(x)
		}

		return x
	case []any:
		for i, child := range x {
			x[i] = sr.walk(op, at, child)
		}

		return x
	default:
		return v
	}
}

// apply runs the first rule whose paths match at.
func (sr *serviceRules) apply(op string, at []string, v any) any {
	if sr == nil {
		return v
	}

	for _, r := range sr.fields {
		if len(r.ops) > 0 && !slices.Contains(r.ops, op) {
			continue
		}

		for _, p := range r.paths {
			if matchPath(strings.Split(p, "."), at) {
				return r.apply(v)
			}
		}
	}

	return v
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

// normalizeMessage applies the service's message rewrite.
func normalizeMessage(service, msg string) string {
	sr := rulesByService[service]
	if sr == nil || sr.message == nil {
		return msg
	}

	return sr.message(msg)
}
