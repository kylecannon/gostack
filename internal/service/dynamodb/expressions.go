package dynamodb

import (
	"context"
	"fmt"
	"slices"

	api "github.com/kylecannon/gostack/internal/api/dynamodb"
	"github.com/kylecannon/gostack/internal/protocol/constraint"
	"github.com/kylecannon/gostack/internal/service/dynamodb/expression"
	"github.com/kylecannon/gostack/internal/service/dynamodb/table"
	"github.com/kylecannon/gostack/internal/service/dynamodb/value"
)

// The messages DynamoDB Local answers for placeholders a request gives with no
// expression to use them.
const (
	msgNamesUnusable  = "ExpressionAttributeNames can only be specified when using expressions"
	msgValuesUnusable = "ExpressionAttributeValues can only be specified when using expressions: "
)

// exprs is the expressions of one request: its placeholders, and the ones its
// expressions have used so far. Every expression a handler parses goes through
// it, so CheckSubstitutions runs first and CheckUnused runs once across all of
// them, and every expression kind a caller sends passes its parser's size check
// before it is lexed.
type exprs struct {
	subs expression.Substitutions
	used map[string]struct{}
	from origin
	// nested is, per expression in the order parsed, the top-level names its
	// paths reach below (checkNested).
	nested [][]string
}

// origin is who wrote the expressions of a request: a caller, whose every
// expression is held to its size, or a PartiQL statement compiled to the call.
// DynamoDB Local bounds the statement's own text, 8,192 bytes, and no
// expression it is compiled to: a WHERE of 4,172 characters, a SELECT of 602
// attributes and an UPDATE of 300 actions are all answered (SQ-412, SQ-452).
// Every parser of an expression takes it, so a new way into one cannot leave it
// out; only ExecuteStatement, BatchExecuteStatement and ExecuteTransaction
// mark their calls with forStatement.
type origin struct {
	statement bool
	// unwritten is, for a statement, the operators its WHERE wrote that the
	// condition or filter it compiles to does not hold: the key equalities and
	// the ANDs that joined them. The image counts them toward the 300 of the
	// WHERE (SQ-454).
	unwritten int
	// shape is, for a SELECT of paths below the top level, how the read takes
	// them from each item its projection keeps (reader.projected).
	shape *selectShape
}

// fromStatement is the origin of a PartiQL statement; the zero origin is a
// request's.
var fromStatement = origin{statement: true}

// originKey marks the context of a call a PartiQL statement compiled to.
type originKey struct{}

// forStatement marks ctx for the item operations a PartiQL statement runs as.
func forStatement(ctx context.Context) context.Context {
	return context.WithValue(ctx, originKey{}, fromStatement)
}

// withUnwritten marks ctx, which forStatement has marked, with the operators of
// the statement's WHERE that its filter does not hold (origin.unwritten).
func withUnwritten(ctx context.Context, operators int) context.Context {
	from := originOf(ctx)
	from.unwritten = operators

	return context.WithValue(ctx, originKey{}, from)
}

// withShape marks ctx, which forStatement has marked, with how a SELECT takes
// its paths from each item (origin.shape).
func withShape(ctx context.Context, shape *selectShape) context.Context {
	from := originOf(ctx)
	from.shape = shape

	return context.WithValue(ctx, originKey{}, from)
}

// originOf is the origin of the call ctx belongs to.
func originOf(ctx context.Context) origin {
	from, _ := ctx.Value(originKey{}).(origin)

	return from
}

// newExprs checks a request's placeholders. from is who wrote its expressions;
// hasExpr is whether the request gives any expression; valuesUsable whether it
// gives one that can name a :value, and nullMembers the members DynamoDB
// Local's message names when it does not.
func newExprs(
	from origin, names map[string]string, values map[string]api.AttributeValue, hasExpr, valuesUsable bool,
	nullMembers string,
) (*exprs, error) {
	err := checkUsable(names, values, hasExpr, valuesUsable, nullMembers)
	if err != nil {
		return nil, err
	}

	x := &exprs{
		subs: expression.Substitutions{Names: names, Values: values},
		used: make(map[string]struct{}, len(names)+len(values)),
		from: from,
	}

	err = expression.CheckSubstitutions(x.subs)
	if err != nil {
		return nil, fmt.Errorf("placeholders: %w", err)
	}

	return x, nil
}

// checkUsable refuses names, and values, in a request that gives no expression
// that can use them. A write checks it before the rest of its legacy
// parameters, where DynamoDB Local does.
//
//nolint:revive // flag-parameter: two facts about the request, not modes
func checkUsable(
	names map[string]string, values map[string]api.AttributeValue, hasExpr, valuesUsable bool, nullMembers string,
) error {
	if names != nil && !hasExpr {
		return value.Invalid(msgNamesUnusable)
	}

	if values != nil && !valuesUsable {
		return value.Invalid(msgValuesUnusable + nullMembers)
	}

	return nil
}

// condition parses a ConditionExpression or FilterExpression, or returns nil
// when src is nil.
//
//nolint:ireturn // the parsed forms are the expression package's interfaces
func (x *exprs) condition(kind expression.Kind, src *string) (expression.Condition, error) {
	if src == nil {
		return nil, nil //nolint:nilnil // no expression
	}

	var (
		c   expression.Condition
		err error
	)

	if x.from.statement {
		c, err = expression.ParseStatementCondition(kind, *src, x.subs, x.used, x.from.unwritten)
	} else {
		c, err = expression.ParseCondition(kind, *src, x.subs, x.used)
	}

	if err != nil {
		return nil, fmt.Errorf("%s: %w", kind, err)
	}

	x.addNested(expression.NestedNames(c))

	return c, nil
}

// projection parses a ProjectionExpression, or returns nil when src is nil.
//
//nolint:ireturn // as condition
func (x *exprs) projection(src *string) (expression.Projection, error) {
	if src == nil {
		return nil, nil //nolint:nilnil // no expression
	}

	parse := expression.ParseProjection
	if x.from.statement {
		parse = expression.ParseStatementProjection
	}

	p, err := parse(*src, x.subs, x.used)
	if err != nil {
		return nil, fmt.Errorf("projection: %w", err)
	}

	x.addNested(expression.NestedPaths(p.Paths()))

	return p, nil
}

// update parses an UpdateExpression, or returns nil when src is nil.
func (x *exprs) update(src *string) (*expression.UpdateExpr, error) {
	return x.updateRanked(src, nil)
}

// updateRanked is update for an expression compiled from a PartiQL UPDATE, whose
// actions rank puts in the statement's order (expression.ParseUpdateRanked).
func (x *exprs) updateRanked(src *string, rank []int) (*expression.UpdateExpr, error) {
	if src == nil {
		return nil, nil //nolint:nilnil // no expression
	}

	parse := expression.ParseUpdateRanked
	if x.from.statement {
		parse = expression.ParseStatementUpdate
	}

	u, err := parse(*src, x.subs, x.used, rank)
	if err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}

	x.addNested(u.NestedNames())

	return u, nil
}

// keyConditionText parses a KeyConditionExpression, which the key schema holds
// to its shape only after the request's placeholders are checked.
func (x *exprs) keyConditionText(src string) (*expression.KeyText, error) {
	kc, err := expression.ParseKeyConditionText(src, x.subs, x.used)
	if err != nil {
		return nil, fmt.Errorf("key condition: %w", err)
	}

	x.addNested(kc.NestedNames())

	return kc, nil
}

// done refuses the placeholders no expression of the request used.
func (x *exprs) done() error {
	err := expression.CheckUnused(x.subs, x.used)
	if err != nil {
		return fmt.Errorf("placeholders: %w", err)
	}

	return nil
}

// msgNestedKey is DynamoDB Local's refusal of a path below a key attribute; the
// table's key attribute follows as "Key: <name>", an index's as "IndexKey:
// <name>", and in a PartiQL write as "Key <name>" (msgKeyPath).
const msgNestedKey = "Key attributes must be scalars; list random access '[]' and map lookup '.' are not allowed: "

// addNested records the names one expression reaches below, when there are any.
func (x *exprs) addNested(names []string) {
	if len(names) > 0 {
		x.nested = append(x.nested, names)
	}
}

// checkNested refuses a path, in any expression parsed so far, that reaches
// below a key attribute of t or of one of its indexes. DynamoDB Local checks
// each expression in turn (nestedKeyError).
func (x *exprs) checkNested(t *table.Table) error {
	for _, names := range x.nested {
		err := nestedKeyError(names, t)
		if err != nil {
			return err
		}
	}

	return nil
}

// nestedSince is the names the expressions parsed since mark reach below,
// as one set; mark is a len(x.nested) taken before them.
func (x *exprs) nestedSince(mark int) []string {
	return slices.Concat(x.nested[mark:]...)
}

// nestedKeyError refuses names, the top-level names of the paths one request
// part reaches below, when one is a key attribute of t or of one of its
// indexes (keyBelow).
func nestedKeyError(names []string, t *table.Table) error {
	name, index := keyBelow(names, t)

	switch {
	case name == "":
		return nil
	case index:
		return value.Invalid(msgNestedKey + "IndexKey: " + name)
	default:
		return value.Invalid(msgNestedKey + "Key: " + name)
	}
}

// keyBelow is the key attribute that names, the top-level names of paths that
// go below the top level, reach below, "" for none: DynamoDB Local walks the
// table's key schema, then each local index's, then each global index's, and
// names the first key attribute names holds, hash before range
// (LocalDBValidatorUtils.validateNoNestedAccessToKeyAttributeInExpression).
// index reports that the attribute is an index's key and not the table's.
func keyBelow(names []string, t *table.Table) (name string, index bool) {
	if len(names) == 0 {
		return "", false
	}

	if name := firstKeyIn(names, t.Key()); name != "" {
		return name, false
	}

	for _, global := range []bool{false, true} {
		for spec := range t.Indexes() {
			if spec.Global != global {
				continue
			}

			if name := firstKeyIn(names, spec.Key); name != "" {
				return name, true
			}
		}
	}

	return "", false
}

// firstKeyIn is the first attribute of key, hash then range, that names holds.
func firstKeyIn(names []string, key table.KeySchema) string {
	for _, attr := range []string{key.Hash.Name, key.Range.Name} {
		if attr != "" && slices.Contains(names, attr) {
			return attr
		}
	}

	return ""
}

// enumError is the generated-validation message for one enum member.
func enumError(member, got, allowed string) error {
	var r constraint.Report
	r.Value(nil, member, got, "Member must satisfy enum value set: ["+allowed+"]")

	return value.Invalid(r.Message())
}

// consumption is what one call consumed: on the table, and on each index it
// read or wrote.
type consumption struct {
	table  float64
	local  map[string]float64
	global map[string]float64
}

// scale multiplies every amount in c by f.
func (c *consumption) scale(f float64) {
	c.table *= f

	for name := range c.local {
		c.local[name] *= f
	}

	for name := range c.global {
		c.global[name] *= f
	}
}

// addIndex adds units on the index spec names.
func (c *consumption) addIndex(spec *table.IndexSpec, units float64) {
	m := &c.local
	if spec.Global {
		m = &c.global
	}

	if *m == nil {
		*m = make(map[string]float64)
	}

	(*m)[spec.Name] += units
}

// report is the ConsumedCapacity ReturnConsumedCapacity asks for, or nil.
func (c *consumption) report(mode *string, tableName string) *api.ConsumedCapacity {
	if mode == nil || (*mode != consumedTotal && *mode != consumedIndexes) {
		return nil
	}

	total := c.table
	for _, u := range c.local {
		total += u
	}

	for _, u := range c.global {
		total += u
	}

	out := &api.ConsumedCapacity{TableName: new(tableName), CapacityUnits: new(total)}
	if *mode == consumedTotal {
		return out
	}

	out.Table = &api.Capacity{CapacityUnits: new(c.table)}
	out.LocalSecondaryIndexes = capacities(c.local)
	out.GlobalSecondaryIndexes = capacities(c.global)

	return out
}

func capacities(m map[string]float64) map[string]api.Capacity {
	if len(m) == 0 {
		return nil
	}

	out := make(map[string]api.Capacity, len(m))
	for name, u := range m {
		out[name] = api.Capacity{CapacityUnits: new(u)}
	}

	return out
}

// writeCapacity is what a write from old to updated consumed, as DynamoDB
// Local counts it: the table's units on the larger image, and on each index
// whose entry the write changed, the larger projected image when the item
// keeps its index key, both when it moves, and the one there is when it
// enters or leaves the index. old is the item as the table stored it, "" for
// none.
func writeCapacity(e *tableEntry, old value.Packed, updated value.Item) consumption {
	return indexedWriteCapacity(e.data.Key(), e.indexSpecs(), old, updated)
}

// indexedWriteCapacity is writeCapacity on a table with key schema key and
// the indexes specs, for a caller that holds the table's lock and so cannot
// take the entry's. The table's units read only the old item's size; the
// old item is unpacked only for a table with indexes, whose units read its
// attributes.
func indexedWriteCapacity(key table.KeySchema, specs []table.IndexSpec, packed value.Packed, updated value.Item,
) consumption {
	c := consumption{table: sizeUnits(max(packed.Size(), value.ItemSize(updated)))}
	if len(specs) == 0 {
		return c
	}

	old := value.Unpack(packed)

	for _, spec := range specs {
		oldIn, newIn := inIndex(&spec, old), inIndex(&spec, updated)

		var oldP, newP value.Item
		if oldIn {
			oldP = spec.Project(key, old)
		}

		if newIn {
			newP = spec.Project(key, updated)
		}

		switch {
		case !oldIn && !newIn:
			continue
		case oldIn && newIn && sameIndexKey(&spec, old, updated):
			if value.EqualItems(oldP, newP) {
				continue
			}

			c.addIndex(&spec, writeUnits(oldP, newP))
		default:
			units := 0.0
			if oldIn {
				units += writeUnits(oldP, nil)
			}

			if newIn {
				units += writeUnits(newP, nil)
			}

			c.addIndex(&spec, units)
		}
	}

	return c
}

// inIndex reports whether item carries every key attribute of the index.
func inIndex(spec *table.IndexSpec, item value.Item) bool {
	if item == nil {
		return false
	}

	if _, ok := item[spec.Key.Hash.Name]; !ok {
		return false
	}

	if spec.Key.HasRange() {
		if _, ok := item[spec.Key.Range.Name]; !ok {
			return false
		}
	}

	return true
}

// sameIndexKey reports whether a and b, both in the index, have one index key.
func sameIndexKey(spec *table.IndexSpec, a, b value.Item) bool {
	for _, name := range []string{spec.Key.Hash.Name, spec.Key.Range.Name} {
		if name == "" {
			continue
		}

		av, bv := a[name], b[name]
		if !value.Equal(&av, &bv) {
			return false
		}
	}

	return true
}

// indexSpecs returns the table's secondary indexes, local then global.
func (e *tableEntry) indexSpecs() []table.IndexSpec {
	e.mu.RLock()
	defer e.mu.RUnlock()

	specs := make([]table.IndexSpec, 0, len(e.meta.Local)+len(e.meta.Global))
	for i := range e.meta.Local {
		specs = append(specs, e.meta.indexSpec(&e.meta.Local[i], false))
	}

	for i := range e.meta.Global {
		specs = append(specs, e.meta.indexSpec(&e.meta.Global[i], true))
	}

	return specs
}
