//nolint:goconst,mnd // generator pools and weights are read where they are drawn
package main

import (
	"context"
	"maps"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

var (
	comparators    = []string{"=", "<>", "<", "<=", ">", ">="}
	keyComparators = []string{"=", "<", "<=", ">", ">="}
)

// condition returns a condition or filter expression.
func (g *gen) condition(depth int) string {
	if depth < maxCondDepth && g.percent(35) {
		switch g.intn(4) {
		case 0:
			return g.condition(depth+1) + " AND " + g.condition(depth+1)
		case 1:
			return g.condition(depth+1) + " OR " + g.condition(depth+1)
		case 2:
			return "NOT " + g.condition(depth+1)
		default:
			return "(" + g.condition(depth+1) + ")"
		}
	}

	switch g.intn(9) {
	case 0, 1, 2:
		return g.operand() + " " + pick(g, comparators) + " " + g.operand()
	case 3:
		return g.operand() + " BETWEEN " + g.operand() + " AND " + g.operand()
	case 4:
		ops := []string{g.operand()}
		for range g.intn(3) {
			ops = append(ops, g.operand())
		}

		return g.operand() + " IN (" + strings.Join(ops, ", ") + ")"
	case 5:
		return pick(g, []string{"attribute_exists", "attribute_not_exists"}) + "(" + g.docPath() + ")"
	case 6:
		return "attribute_type(" + g.docPath() + ", " + g.bind(str(pick(g, typeCodes))) + ")"
	case 7:
		return pick(g, []string{"begins_with", "contains"}) + "(" + g.docPath() + ", " + g.operand() + ")"
	default:
		return "size(" + g.docPath() + ") " + pick(g, comparators) + " " + g.operand()
	}
}

// operand is a path, a value or a size().
func (g *gen) operand() string {
	switch n := g.intn(10); {
	case n < 5:
		return g.docPath()
	case n < 8:
		return g.scalar()
	case n < 9:
		return g.value()
	default:
		return "size(" + g.docPath() + ")"
	}
}

// numOperand is a number-valued operand for + and -.
func (g *gen) numOperand() string {
	if g.percent(10) {
		return g.operand()
	}

	if g.percent(50) {
		return g.bind(num(pick(g, numPool)))
	}

	return g.name(pick(g, []string{"size", "sk"}))
}

// conditionCase tests condition expressions two ways: as a Scan filter, and as
// the condition of a PutItem that writes a fixed item back unchanged, so the
// table stays fixed whether the condition holds or not.
func conditionCase(seed uint64) *Case {
	const lang = "condition"

	return &Case{Name: genName(lang, seed), Seed: seed, Body: func(ctx context.Context, s *Session) {
		g := newGen(lang, seed)
		expr := g.breakText(g.condition(0))

		if seed%2 == 0 {
			in := &dynamodb.ScanInput{
				TableName: aws.String(genTable), FilterExpression: aws.String(expr),
				ExpressionAttributeNames: g.attrNames(), ExpressionAttributeValues: g.attrValues(),
			}
			if g.percent(20) {
				in.IndexName = aws.String("byColor")
			}

			_, _ = call(ctx, s, "Scan", in, s.side.ddb.Scan)

			return
		}

		items := genItems()
		in := &dynamodb.PutItemInput{
			TableName: aws.String(genTable), Item: items[seed%uint64(len(items))],
			ConditionExpression:      aws.String(expr),
			ExpressionAttributeNames: g.attrNames(), ExpressionAttributeValues: g.attrValues(),
		}
		if g.percent(50) {
			in.ReturnValuesOnConditionCheckFailure = types.ReturnValuesOnConditionCheckFailureAllOld
		}

		_, _ = call(ctx, s, "PutItem", in, s.side.ddb.PutItem)
	}}
}

// keyTarget is a table or index the key-condition generator queries.
type keyTarget struct {
	index              string
	hash, hashType     string
	rng, rngType       string
	keysOnly, isGlobal bool
}

var keyTargets = []keyTarget{
	{hash: "pk", hashType: "S", rng: "sk", rngType: "N"},
	{index: "byColor", hash: "color", hashType: "S", rng: "size", rngType: "N", isGlobal: true},
	{index: "byName", hash: "pk", hashType: "S", rng: "name", rngType: "S", keysOnly: true},
}

// sortCondition is a condition on the range key.
func (g *gen) sortCondition(t keyTarget) string {
	rng := g.name(t.rng)

	switch g.intn(5) {
	case 0:
		return rng + " BETWEEN " + g.typed(t.rngType) + " AND " + g.typed(t.rngType)
	case 1:
		return "begins_with(" + rng + ", " + g.typed(t.rngType) + ")"
	default:
		return rng + " " + pick(g, keyComparators) + " " + g.typed(t.rngType)
	}
}

// keyCondition builds a key condition for t: a hash equality and an optional
// range condition, then one of the mistakes DynamoDB refuses a quarter of
// the time.
func (g *gen) keyCondition(t keyTarget) string {
	hash := g.name(t.hash) + " = " + g.typed(t.hashType)

	var expr string

	switch n := g.intn(10); {
	case n < 3:
		expr = hash
	case n < 9:
		expr = hash + " AND " + g.sortCondition(t)
	default:
		expr = "(" + g.sortCondition(t) + ") AND (" + hash + ")"
	}

	if !g.percent(invalidPercent) {
		return expr
	}

	mistakes := []func() string{
		func() string { return hash + " OR " + g.sortCondition(t) },
		func() string { return hash + " AND " + g.name("flag") + " = " + g.value() },
		func() string { return g.name(t.hash) + " < " + g.typed(t.hashType) },
		func() string { return hash + " AND " + g.sortCondition(t) + " AND " + g.sortCondition(t) },
		func() string { return g.sortCondition(t) },
		func() string { return g.name(t.hash) + " IN (" + g.typed(t.hashType) + ")" },
		func() string { return "NOT " + hash },
		func() string { return "size(" + g.name(t.hash) + ") = " + g.value() },
		func() string { return hash + " AND " + g.name(t.rng) + " <> " + g.typed(t.rngType) },
		func() string { return g.breakText(expr) },
	}

	return pick(g, mistakes)()
}

// keyConditionCase queries the fixed table or one of its indexes.
func keyConditionCase(seed uint64) *Case {
	const lang = "key-condition"

	return &Case{Name: genName(lang, seed), Seed: seed, Body: func(ctx context.Context, s *Session) {
		g := newGen(lang, seed)
		t := pick(g, keyTargets)
		in := &dynamodb.QueryInput{TableName: aws.String(genTable), KeyConditionExpression: aws.String(g.keyCondition(t))}

		if t.index != "" {
			in.IndexName = aws.String(t.index)
		}

		if g.percent(30) {
			in.ScanIndexForward = aws.Bool(false)
		}

		if g.percent(20) {
			in.Limit = aws.Int32(int32(g.intn(5))) //nolint:gosec // a small count
		}

		if g.percent(10) {
			in.ConsistentRead = aws.Bool(true)
		}

		if g.percent(15) {
			in.Select = pick(g, types.SelectCount.Values())
		}

		if g.percent(15) {
			in.FilterExpression = aws.String(g.condition(maxCondDepth - 1))
		}

		in.ExpressionAttributeNames, in.ExpressionAttributeValues = g.attrNames(), g.attrValues()
		_, _ = call(ctx, s, "Query", in, s.side.ddb.Query)
	}}
}

// projection returns a projection expression of one to four paths, now and
// then with a duplicate or an overlapping path, which DynamoDB refuses.
func (g *gen) projection() string {
	paths := []string{g.docPath()}
	for range g.intn(4) {
		paths = append(paths, g.docPath())
	}

	switch g.intn(10) {
	case 0:
		paths = append(paths, paths[0])
	case 1:
		paths = append(paths, paths[0]+"."+g.name(pick(g, subNames)))
	default:
	}

	return strings.Join(paths, ", ")
}

// projectionCase reads with a projection: a GetItem of a fixed key (one that
// no item has, now and then), a Query of one partition, or a Scan page.
func projectionCase(seed uint64) *Case {
	const lang = "projection"

	return &Case{Name: genName(lang, seed), Seed: seed, Body: func(ctx context.Context, s *Session) {
		g := newGen(lang, seed)
		proj := g.breakText(g.projection())

		switch seed % 3 {
		case 0:
			k := item{"pk": str(pick(g, genPartitions)), "sk": num(strconv.Itoa(g.intn(genSorts+1) + 1))}
			in := &dynamodb.GetItemInput{
				TableName: aws.String(genTable), Key: k, ProjectionExpression: aws.String(proj),
				ExpressionAttributeNames: g.attrNames(),
			}
			_, _ = call(ctx, s, "GetItem", in, s.side.ddb.GetItem)
		case 1:
			in := &dynamodb.QueryInput{
				TableName: aws.String(genTable), ProjectionExpression: aws.String(proj),
				KeyConditionExpression: aws.String("pk = " + g.bind(str(pick(g, genPartitions)))),
			}
			if g.percent(30) {
				in.IndexName = aws.String("byName")
			}

			in.ExpressionAttributeNames, in.ExpressionAttributeValues = g.attrNames(), g.attrValues()
			_, _ = call(ctx, s, "Query", in, s.side.ddb.Query)
		default:
			in := &dynamodb.ScanInput{
				TableName: aws.String(genTable), ProjectionExpression: aws.String(proj), Limit: aws.Int32(3),
				ExpressionAttributeNames: g.attrNames(), ExpressionAttributeValues: g.attrValues(),
			}
			_, _ = call(ctx, s, "Scan", in, s.side.ddb.Scan)
		}
	}}
}

// update returns an update expression of one to three clauses.
func (g *gen) update() string {
	kinds := []string{"SET", "REMOVE", "ADD", "DELETE"}
	g.r.Shuffle(len(kinds), func(i, j int) { kinds[i], kinds[j] = kinds[j], kinds[i] })
	kinds = kinds[:g.intn(2)+1]

	if g.percent(5) {
		kinds = append(kinds, kinds[0])
	}

	clauses := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		actions := []string{g.updateAction(kind)}
		if g.percent(30) {
			actions = append(actions, g.updateAction(kind))
		}

		clauses = append(clauses, kind+" "+strings.Join(actions, ", "))
	}

	return strings.Join(clauses, " ")
}

func (g *gen) updateAction(kind string) string {
	switch kind {
	case "SET":
		return g.docPath() + " = " + g.setOperand()
	case "REMOVE":
		return g.docPath()
	case "ADD":
		// ADD and DELETE work on top-level number and set attributes.
		target := g.name(pick(g, []string{"size", "nums", "tags", "newattr", "m"}))
		if g.percent(50) {
			return target + " " + g.bind(num(pick(g, numPool)))
		}

		return target + " " + g.bind(g.setValue())
	default:
		return g.name(pick(g, []string{"nums", "tags", "newattr", "color"})) + " " + g.bind(g.setValue())
	}
}

// setOperand is the right side of a SET action.
func (g *gen) setOperand() string {
	switch g.intn(6) {
	case 0:
		return g.numOperand() + " + " + g.numOperand()
	case 1:
		return g.numOperand() + " - " + g.numOperand()
	case 2:
		lists := []string{g.name("l"), g.bind(list(g.attrValue(1)))}
		if g.percent(20) {
			lists[1] = g.operand()
		}

		return "list_append(" + lists[g.intn(2)] + ", " + lists[g.intn(2)] + ")"
	case 3:
		return "if_not_exists(" + g.docPath() + ", " + g.operand() + ")"
	default:
		return g.operand()
	}
}

// updateCase writes a fresh copy of a fixed item to the scratch table, keyed
// by the seed, updates it and deletes it.
func updateCase(seed uint64) *Case {
	const lang = "update"

	key := func() item { return item{"pk": str("u"), "sk": num(strconv.FormatUint(seed, 10))} }

	return &Case{
		Name: genName(lang, seed), Seed: seed,
		Setup: func(ctx context.Context, s *Session) {
			items := genItems()
			it := items[seed%uint64(len(items))]
			maps.Copy(it, key())
			putItem(ctx, s, scratchTable, it)
		},
		Body: func(ctx context.Context, s *Session) {
			g := newGen(lang, seed)
			in := &dynamodb.UpdateItemInput{
				TableName: aws.String(scratchTable), Key: key(), UpdateExpression: aws.String(g.breakText(g.update())),
				ReturnValues: pick(g, types.ReturnValueNone.Values()),
			}

			if g.percent(10) {
				in.ConditionExpression = aws.String(g.condition(maxCondDepth - 1))
			}

			in.ExpressionAttributeNames, in.ExpressionAttributeValues = g.attrNames(), g.attrValues()
			_, _ = call(ctx, s, "UpdateItem", in, s.side.ddb.UpdateItem)
		},
		Teardown: func(ctx context.Context, s *Session) { deleteItem(ctx, s, scratchTable, key()) },
	}
}

func deleteItem(ctx context.Context, s *Session, table string, key item) {
	in := &dynamodb.DeleteItemInput{TableName: aws.String(table), Key: key}
	_, _ = call(ctx, s, "DeleteItem", in, s.side.ddb.DeleteItem)
}
