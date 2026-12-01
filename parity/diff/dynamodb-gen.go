package main

import (
	"fmt"
	"hash/fnv"
	"maps"
	"math/rand/v2"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Generator shape. A generated case is valid as built and then broken with
// probability invalidPercent, so both servers' validation and evaluation are
// exercised.
const (
	invalidPercent = 25
	maxCondDepth   = 3
	maxValueDepth  = 2
	maxPathSteps   = 3
	maxListIndex   = 4
	maxSetMembers  = 4
)

// generator builds the case of one seed for one language.
type generator struct {
	lang  string
	build func(seed uint64) *Case
}

// dynamodbGenerators is every generated language: the four DynamoDB expression
// languages and PartiQL.
var dynamodbGenerators = []generator{
	{lang: "condition", build: conditionCase},
	{lang: "key-condition", build: keyConditionCase},
	{lang: "projection", build: projectionCase},
	{lang: "update", build: updateCase},
	{lang: "partiql", build: partiqlCase},
}

// genName names the case of a seed: dynamodb/gen/<lang>/seed=<seed>.
func genName(lang string, seed uint64) string {
	return "dynamodb/gen/" + lang + seedSuffix + strconv.FormatUint(seed, 10)
}

// gen is one case's random source and the placeholders it has used. A case
// body makes a new gen from the seed on each side, so both sides build the
// same request without sharing one.
type gen struct {
	r      *rand.Rand
	names  map[string]string
	values map[string]types.AttributeValue
	// order lists the name placeholders in the order they were made, so
	// reusing one does not depend on map iteration.
	order []string
}

func newGen(lang string, seed uint64) *gen {
	h := fnv.New64a()
	_, _ = h.Write([]byte(lang))

	return &gen{
		r:      rand.New(rand.NewPCG(seed, h.Sum64())), //nolint:gosec // reproducible inputs, not secrets
		names:  map[string]string{},
		values: map[string]types.AttributeValue{},
	}
}

func (g *gen) intn(n int) int { return g.r.IntN(n) }

func (g *gen) percent(p int) bool { return g.r.IntN(100) < p }

func pick[T any](g *gen, xs []T) T { return xs[g.r.IntN(len(xs))] }

// selectValues and returnValues are the Select and ReturnValues enums, listed
// here so an SDK that adds a value does not change what a seed builds.
var (
	selectValues = []types.Select{
		types.SelectAllAttributes, types.SelectAllProjectedAttributes, types.SelectSpecificAttributes, types.SelectCount,
	}
	returnValues = []types.ReturnValue{
		types.ReturnValueNone, types.ReturnValueAllOld, types.ReturnValueUpdatedOld,
		types.ReturnValueAllNew, types.ReturnValueUpdatedNew,
	}
)

// The pools the generators draw from. topAttrs are genItems' attributes and
// one that no item has; subNames the keys of their nested maps.
var (
	topAttrs = []string{
		"pk", "sk", "color", "size", "name", "tags", "nums", "bin", "flag", "nothing", "m", "l", "a.b", "missing",
	}
	subNames = []string{"a", "b", "c", "l", "x"}
	strPool  = []string{"red", "blue", "a", "b", "a-item-1", "x", "", "deep", "common", "t1", "first", "b5"}
	numPool  = []string{
		"1", "2", "0", "-1", "10", "3.5", "1e2", "40", "99999999999999999999999999999999999999", "0.0000001", "-0", "1.0",
	}
	typeCodes = []string{"S", "N", "B", "BOOL", "NULL", "SS", "NS", "BS", "L", "M", "X"}
	// keyStrings are string key values: partitions, colors and names the items have, and one no key may be.
	keyStrings = []string{"a", "b", "c", "red", "blue", "green", "a-item-1", "b-item-2", "c-item-4", "a-item", ""}
)

// mustQuote are the attributes a path names through a placeholder most of
// the time: reserved words, and the name with a dot.
var mustQuote = map[string]bool{"size": true, "name": true, "a.b": true, "missing": true}

// realPaths are paths every genItems item resolves, as attribute names and
// steps; docPath draws most paths from here so most inputs are valid.
var realPaths = [][]string{
	{"color"},
	{"size"},
	{"name"},
	{"tags"},
	{"nums"},
	{"bin"},
	{"flag"},
	{"m"},
	{"l"},
	{"a.b"},
	{"m", ".a"},
	{"m", ".b"},
	{"m", ".l"},
	{"m", ".l", "[0]"},
	{"m", ".l", "[2]", ".c"},
	{"l", "[0]"},
	{"l", "[1]"},
	{"l", "[2]", "[0]"},
	{"missing"},
	{"m", ".x"},
}

// docPath is a path that resolves on the fixed items most of the time, and a
// random one otherwise.
func (g *gen) docPath() string {
	if g.percent(30) {
		return g.path()
	}

	steps := pick(g, realPaths)

	var b strings.Builder

	b.WriteString(g.name(steps[0]))

	for _, st := range steps[1:] {
		if st[0] == '.' {
			b.WriteString("." + g.name(st[1:]))
		} else {
			b.WriteString(st)
		}
	}

	return b.String()
}

// scalar binds a string or number value.
func (g *gen) scalar() string {
	if g.percent(50) {
		return g.bind(num(pick(g, numPool)))
	}

	return g.bind(str(pick(g, strPool)))
}

// name returns an attribute name as an expression writes it: bare, or through
// a #placeholder, which it records.
func (g *gen) name(attr string) string {
	if (mustQuote[attr] && g.percent(90)) || g.percent(25) {
		for _, k := range g.order {
			if g.names[k] == attr && g.percent(50) {
				return k
			}
		}

		key := "#n" + strconv.Itoa(len(g.order))
		g.names[key] = attr
		g.order = append(g.order, key)

		return key
	}

	return attr
}

// path returns a document path: an attribute and up to maxPathSteps map keys
// or list indexes.
func (g *gen) path() string {
	return g.pathFrom(pick(g, topAttrs))
}

func (g *gen) pathFrom(top string) string {
	var b strings.Builder

	b.WriteString(g.name(top))

	for range g.intn(maxPathSteps) {
		if g.percent(50) {
			b.WriteString("." + g.name(pick(g, subNames)))
		} else {
			b.WriteString("[" + strconv.Itoa(g.intn(maxListIndex)) + "]")
		}
	}

	return b.String()
}

// value records an attribute value under a new :placeholder and returns it.
func (g *gen) value() string {
	return g.bind(g.attrValue(0))
}

func (g *gen) bind(v types.AttributeValue) string {
	key := ":v" + strconv.Itoa(len(g.values))
	g.values[key] = v

	return key
}

// typed returns a placeholder for a value of a key type, S or N, which is
// the wrong type one time in ten.
func (g *gen) typed(typ string) string {
	if g.percent(10) {
		typ = map[string]string{"S": "N", "N": "S"}[typ]
	}

	if typ == "N" {
		return g.bind(num(pick(g, numPool)))
	}

	return g.bind(str(pick(g, keyStrings)))
}

func (g *gen) attrValue(depth int) types.AttributeValue {
	const kinds = 10

	k := g.intn(kinds)
	if depth >= maxValueDepth && k >= 8 {
		k = g.intn(8)
	}

	switch k {
	case 0, 1:
		return str(pick(g, strPool))
	case 2, 3:
		return num(pick(g, numPool))
	case 4:
		return bin([]byte{byte(g.intn(256)), 0xff}) //nolint:gosec // intn(256) fits a byte
	case 5:
		return boolv(g.percent(50))
	case 6:
		return null()
	case 7:
		return g.setValue()
	case 8:
		return list(g.attrValue(depth+1), g.attrValue(depth+1))
	default:
		return doc(item{pick(g, subNames): g.attrValue(depth + 1)})
	}
}

// setValue is a string or number set, sometimes with a duplicate member or
// empty, which DynamoDB refuses.
func (g *gen) setValue() types.AttributeValue {
	numbers := g.percent(50)

	pool := strPool
	if numbers {
		pool = numPool
	}

	members := make([]string, 1, maxSetMembers)
	members[0] = pick(g, pool)

	for range g.intn(maxSetMembers) {
		members = append(members, pick(g, pool))
	}

	if g.percent(5) {
		members = nil
	}

	if numbers {
		return numSet(members...)
	}

	return strSet(members...)
}

// breakText makes a valid expression invalid, invalidPercent of the time: it
// drops or inserts a character or token, truncates it, empties it, leaves a
// placeholder unused or references one that is not defined.
func (g *gen) breakText(expr string) string {
	if !g.percent(invalidPercent) || expr == "" {
		return expr
	}

	tokens := []string{"(", ")", ",", " AND ", " = ", "#undefined", ":undefined", "size", ".", "[", "]", " SET "}

	switch at := g.intn(len(expr)); g.intn(7) {
	case 0:
		return expr[:at] + expr[at+1:]
	case 1:
		return expr[:at] + pick(g, tokens) + expr[at:]
	case 2:
		return expr[:at]
	case 3:
		g.names["#unused"] = "unused"
	case 4:
		g.values[":unused"] = str("unused")
	case 5:
		return strings.Replace(expr, ":v", ":missing", 1)
	default:
		return ""
	}

	return expr
}

// attrNames and attrValues are the placeholders used, or nil when none were.
func (g *gen) attrNames() map[string]string {
	if len(g.names) == 0 {
		return nil
	}

	return maps.Clone(g.names)
}

func (g *gen) attrValues() map[string]types.AttributeValue {
	if len(g.values) == 0 {
		return nil
	}

	return maps.Clone(g.values)
}

// genItems are the fixed items of the generated cases' table: three
// partitions of four items, every attribute type, nesting to three levels, an
// attribute named with a reserved word (name, size) and one with a dot.
func genItems() []item {
	colors := []string{"red", "blue", "green"}
	out := make([]item, 0, len(genPartitions)*genSorts)

	for p, pk := range genPartitions {
		for sk := 1; sk <= genSorts; sk++ {
			i := p*genSorts + sk
			it := item{
				"pk":    str(pk),
				"sk":    num(strconv.Itoa(sk)),
				"color": str(colors[i%len(colors)]),
				"size":  num(strconv.Itoa(i * 10)),
				"name":  str(fmt.Sprintf("%s-item-%d", pk, sk)),
				"tags":  strSet("t"+strconv.Itoa(i%3), "common"),
				"nums":  numSet("0.5", strconv.Itoa(i)),
				"bin":   bin([]byte{byte(i), 0xff}),
				"flag":  boolv(i%2 == 0),
				"m": doc(item{
					"a": num(strconv.Itoa(i)),
					"b": str("b" + strconv.Itoa(i)),
					"l": list(num("1"), str("x"), doc(item{"c": str("deep")})),
				}),
				"l":   list(str("first"), num(strconv.Itoa(i)), list(boolv(true))),
				"a.b": str("dotted"),
			}

			if i%4 == 0 {
				it["nothing"] = null()
			}

			if i%3 == 0 {
				delete(it, "color")
			}

			out = append(out, it)
		}
	}

	return out
}

// genPartitions and genSorts shape genItems.
var genPartitions = []string{"a", "b", "c"}

const genSorts = 4
