package main

import (
	"context"
	"encoding/json/v2"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	"github.com/aws/aws-sdk-go-v2/service/sns/types"
)

// The filter policy generator's shape. Each case subscribes a FIFO queue to
// a FIFO topic through one generated policy, publishes filterMessages
// generated messages, clears the policy and publishes a sentinel: the
// messages the policy let through are those read before it, in publish order.
const (
	// filterLang names the generated filter policy cases, sns/gen/filter.
	filterLang = "filter"
	// filterCasesMax caps the filter cases of a full run: each holds a topic,
	// a queue and a read to the sentinel, so the 10000 of a generator that
	// sends calls only would take hours.
	filterCasesMax = 200
	filterMessages = 8
	// bodyScopePercent is how often a policy filters on the message body.
	bodyScopePercent = 30
	// orPercent is how often a policy is a $or of two.
	orPercent = 15
	// nestPercent is how often a body policy nests a key under "n".
	nestPercent = 30
	// keyPercent is how often a policy names each key.
	keyPercent = 50
	// existsPercent is how often a key's one condition is an exists, and
	// existsTruePercent how often that is exists true.
	existsPercent     = 10
	existsTruePercent = 50
	maxConditions     = 3
	// rangeSpan bounds how far a numeric range's upper bound is above its
	// lower one.
	rangeSpan = 20
	// listPercent is how often a message value is a list of two.
	listPercent = 25
	// presentPercent is how often a message holds each key.
	presentPercent = 70
	// nestedPercent is how often a message body holds the keys under "n" too.
	nestedPercent = 50
	sentinel      = "end"
	scopeBody     = "MessageBody"
)

// The keys and values policies and messages are drawn from, few enough that
// a policy matches some of the messages. A key holds values of one type:
// numberKey numbers, the others strings, and only a string key takes a
// string operator (prefix, suffix, equals-ignore-case, anything-but prefix).
// LocalStack answers a Publish 500 when one meets a number ("'int' object
// has no attribute 'startswith'"), so such a pair compares nothing.
const (
	numberKey = "c"
	filterRed = "red"
)

var (
	filterKeys    = []string{"a", "b", numberKey}
	filterStrings = []string{"x", "y", "xy", "Yx", filterRed, "re"}
	filterNumbers = []float64{0, 1, 1.5, 10, -3, 100}
	filterAffixes = []string{"x", "r", "re", "y", "d"}
)

// snsFilterCases are the generated filter policy cases of opts' seeds, at
// most filterCasesMax of them unless a seed is named.
func snsFilterCases(opts corpusOptions) []*Case {
	seeds := opts.seeds()
	if opts.seed == 0 {
		seeds = seeds[:min(len(seeds), filterCasesMax)]
	}

	out := make([]*Case, 0, len(seeds))
	for _, seed := range seeds {
		out = append(out, filterCase(seed))
	}

	return out
}

// filterCase is the case of one seed. Both sides build the same policy and
// messages from the seed.
func filterCase(seed uint64) *Case {
	name := serviceSNS + "/gen/" + filterLang + seedSuffix + strconv.FormatUint(seed, 10)
	c := withQueue(name, map[string]string{attrFifoTopic: valTrue}, place{},
		func(ctx context.Context, s *Session, arn, queue, url string) {
			g := newGen(serviceSNS+"/"+filterLang, seed)

			scope := "MessageAttributes"
			if g.percent(bodyScopePercent) {
				scope = scopeBody
			}

			sub := subscribe(ctx, s, &sns.SubscribeInput{
				TopicArn: aws.String(arn), Protocol: aws.String(protoSQS),
				Endpoint: aws.String(queue),
				Attributes: map[string]string{
					attrRawDelivery: valTrue, attrFilterScope: scope, attrFilterPolicy: marshal(g.filterPolicy(scope)),
				},
			})
			if sub == nil {
				return
			}

			for i := range filterMessages {
				in := message(arn, withGroup("g"), withDedup(strconv.Itoa(i)))
				if scope == scopeBody {
					doc := g.filterDocument()
					doc["i"] = i
					in.Message = aws.String(marshal(doc))
				} else {
					in.Message = aws.String("m" + strconv.Itoa(i))
					in.MessageAttributes = g.filterAttributes()
				}

				publish(ctx, s, in)
			}

			setSubscriptionAttribute(ctx, s, aws.ToString(sub.SubscriptionArn), attrFilterPolicy, aws.String(""))
			publish(ctx, s, message(arn, withGroup("g"), withDedup(sentinel), withBody(sentinel)))

			got := delivered(ctx, s, place{}, url, until(sentinel))

			bodies := make([]string, 0, len(got))
			for _, m := range got {
				if b := aws.ToString(m.Body); b != sentinel {
					bodies = append(bodies, b)
				}
			}

			s.fact("let through", bodies)
		})

	c.Seed = seed

	return c
}

func marshal(v any) string {
	b, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		panic("parity-diff: a generated filter value does not marshal: " + err.Error())
	}

	return string(b)
}

// filterPolicy is a filter policy over the keys for scope: one to three of
// them, each with one to three conditions, or a $or of two such.
func (g *gen) filterPolicy(scope string) map[string]any {
	if g.percent(orPercent) {
		return map[string]any{"$or": []any{g.filterConjunction(scope), g.filterConjunction(scope)}}
	}

	return g.filterConjunction(scope)
}

func (g *gen) filterConjunction(scope string) map[string]any {
	p := map[string]any{}

	for _, k := range filterKeys {
		if g.percent(keyPercent) || (k == filterKeys[len(filterKeys)-1] && len(p) == 0) {
			p[k] = g.filterConditions(k)
		}
	}

	if scope == scopeBody && g.percent(nestPercent) {
		return map[string]any{"n": p}
	}

	return p
}

// filterConditions is the list of key's conditions: an exists alone, or one
// to three others.
func (g *gen) filterConditions(key string) []any {
	if g.percent(existsPercent) {
		return []any{map[string]any{"exists": g.percent(existsTruePercent)}}
	}

	n := 1 + g.intn(maxConditions)
	out := make([]any, 0, n)

	for range n {
		out = append(out, g.filterCondition(key))
	}

	return out
}

// filterCondition is one condition on key: the first four kinds for
// numberKey, which takes no string operator, any of them for another key.
func (g *gen) filterCondition(key string) any {
	kinds := []func() any{
		func() any { return pick(g, filterStrings) },
		func() any { return pick(g, filterNumbers) },
		func() any { return map[string]any{"anything-but": g.filterAnythingBut(key)} },
		func() any { return map[string]any{"numeric": g.filterNumeric()} },
		func() any { return map[string]any{"prefix": pick(g, filterAffixes)} },
		func() any { return map[string]any{"suffix": pick(g, filterAffixes)} },
		func() any { return map[string]any{"equals-ignore-case": pick(g, filterStrings)} },
		func() any { return map[string]any{"equals-ignore-case": pick(g, filterStrings)} },
	}
	if key == numberKey {
		kinds = kinds[:4]
	}

	return pick(g, kinds)()
}

// filterAnythingBut is an anything-but on key: an anything-but prefix only
// for a key of strings.
func (g *gen) filterAnythingBut(key string) any {
	kinds := []func() any{
		func() any { return pick(g, filterStrings) },
		func() any { return pick(g, filterNumbers) },
		func() any { return []any{pick(g, filterNumbers), pick(g, filterNumbers)} },
		func() any { return map[string]any{"prefix": pick(g, filterAffixes)} },
	}
	if key == numberKey {
		kinds = kinds[:3]
	}

	return pick(g, kinds)()
}

// filterNumeric is a numeric condition: one comparison, or a range from a
// lower bound to a greater upper one.
func (g *gen) filterNumeric() []any {
	lo := pick(g, filterNumbers)

	return pick(g, []func() []any{
		func() []any { return []any{"=", lo} },
		func() []any { return []any{pick(g, []string{">", ">=", "<", "<="}), lo} },
		func() []any {
			hi := lo + 1 + float64(g.intn(rangeSpan))

			return []any{pick(g, []string{">", ">="}), lo, pick(g, []string{"<", "<="}), hi}
		},
	})()
}

// filterValue is a message value of key: a string or a list of two for a key
// of strings, a number or a list of two for numberKey.
func (g *gen) filterValue(key string) any {
	one := func() any { return pick(g, filterStrings) }
	if key == numberKey {
		one = func() any { return pick(g, filterNumbers) }
	}

	if g.percent(listPercent) {
		return []any{one(), one()}
	}

	return one()
}

// filterDocument is a message body: filterFields, and sometimes the same
// again under "n".
func (g *gen) filterDocument() map[string]any {
	doc := g.filterFields()
	if g.percent(nestedPercent) {
		doc["n"] = g.filterFields()
	}

	return doc
}

// filterFields holds each key with a value, or not.
func (g *gen) filterFields() map[string]any {
	doc := map[string]any{}

	for _, k := range filterKeys {
		if g.percent(presentPercent) {
			doc[k] = g.filterValue(k)
		}
	}

	return doc
}

// filterAttributes are a message's attributes: each key with a String,
// Number or String.Array value, or missing.
func (g *gen) filterAttributes() map[string]types.MessageAttributeValue {
	attrs := map[string]types.MessageAttributeValue{}

	for _, k := range filterKeys {
		if !g.percent(presentPercent) {
			continue
		}

		switch v := g.filterValue(k).(type) {
		case string:
			attrs[k] = strAttr(v)
		case float64:
			attrs[k] = types.MessageAttributeValue{
				DataType: aws.String("Number"), StringValue: aws.String(strconv.FormatFloat(v, 'f', -1, 64)),
			}
		default:
			attrs[k] = types.MessageAttributeValue{
				DataType: aws.String("String.Array"), StringValue: aws.String(marshal(v)),
			}
		}
	}

	return attrs
}
