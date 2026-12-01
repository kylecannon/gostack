package main

import (
	"cmp"
	"context"
	"regexp"
	"strings"
)

// defaultGenerated is how many cases each generator makes in a full run.
const defaultGenerated = 10000

// corpusOptions shapes the generated part of a corpus.
type corpusOptions struct {
	// generated is the number of cases per generator.
	generated int
	// seedBase is the seed of each generator's first case; case i has seedBase+i.
	seedBase uint64
	// seed, when nonzero, keeps only the generated cases of that seed.
	seed uint64
}

// seeds lists the seeds a generator makes cases for.
func (o corpusOptions) seeds() []uint64 {
	if o.seed != 0 {
		return []uint64{o.seed}
	}

	out := make([]uint64, o.generated)
	for i := range out {
		out[i] = o.seedBase + uint64(i)
	}

	return out
}

// corpus is one service's cases. First and last run in order, alone, before
// and after the rest: they build and remove what the generated cases share.
// The other cases are independent and run concurrently.
type corpus struct {
	service string
	first   []*Case
	cases   []*Case
	last    []*Case
	warm    func(ctx context.Context, a, b *side) error
}

// corpusBuilders holds each service's corpus.
var corpusBuilders = map[string]func(corpusOptions) *corpus{
	serviceDynamoDB: dynamodbCorpus,
	serviceSNS:      snsCorpus,
}

// filter keeps the cases whose name matches re. First and last stay when any
// case stays, since the kept cases may need them.
func (c *corpus) filter(re *regexp.Regexp) *corpus {
	out := &corpus{service: c.service, warm: c.warm}

	for _, cs := range c.cases {
		if re.MatchString(cs.Name) {
			out.cases = append(out.cases, cs)
		}
	}

	if len(out.cases) > 0 {
		out.first, out.last = c.first, c.last
	}

	return out
}

// all lists every case of the corpus.
func (c *corpus) all() []*Case {
	out := make([]*Case, 0, len(c.first)+len(c.cases)+len(c.last))
	out = append(out, c.first...)
	out = append(out, c.cases...)

	return append(out, c.last...)
}

// seedSuffix separates a generated case's language from its seed.
const seedSuffix = "/seed="

// compareDifferences orders differences by case, seed and call, so a report
// does not depend on which worker finished first.
func compareDifferences(a, b Difference) int {
	an, _, _ := strings.Cut(a.Case, seedSuffix)
	bn, _, _ := strings.Cut(b.Case, seedSuffix)

	return cmp.Or(strings.Compare(an, bn), cmp.Compare(a.Seed, b.Seed), cmp.Compare(a.Index, b.Index))
}
