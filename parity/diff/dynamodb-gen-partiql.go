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

// pq builds one PartiQL statement and the parameters its ? markers take.
type pq struct {
	*gen

	params []types.AttributeValue
}

// partiqlKey is the hash key of the scratch item a PartiQL write case owns.
const partiqlKey = "q"

// literal is a PartiQL value: a scalar, a set, a list, a tuple or a ? marker.
func (p *pq) literal(depth int) string {
	switch p.intn(12) {
	case 0, 1:
		return "'" + pick(p.gen, strPool) + "'"
	case 2, 3:
		return pick(p.gen, numPool)
	case 4:
		return pick(p.gen, []string{"true", "false", "null", "MISSING"})
	case 5:
		return "<<'" + pick(p.gen, strPool) + "', '" + pick(p.gen, strPool) + "'>>"
	case 6:
		return "<<" + pick(p.gen, numPool) + ", " + pick(p.gen, numPool) + ">>"
	case 7:
		if depth < maxValueDepth {
			return "[" + p.literal(depth+1) + ", " + p.literal(depth+1) + "]"
		}

		return "[]"
	case 8:
		if depth < maxValueDepth {
			return "{'" + pick(p.gen, subNames) + "': " + p.literal(depth+1) + "}"
		}

		return "{}"
	default:
		p.params = append(p.params, p.attrValue(depth))

		return "?"
	}
}

// ppath is a PartiQL path: an attribute, quoted now and then, and up to two
// map keys or list indexes.
func (p *pq) ppath() string {
	attr := pick(p.gen, topAttrs)

	var b strings.Builder

	if mustQuote[attr] || p.percent(20) {
		b.WriteString(`"` + attr + `"`)
	} else {
		b.WriteString(attr)
	}

	for range p.intn(maxPathSteps) {
		if p.percent(50) {
			b.WriteString("." + pick(p.gen, subNames))
		} else {
			b.WriteString("[" + strconv.Itoa(p.intn(maxListIndex)) + "]")
		}
	}

	return b.String()
}

// where is a WHERE clause over the fixed table: key equalities half the time,
// with other predicates joined by AND or OR.
func (p *pq) where() string {
	var preds []string

	if p.percent(50) {
		preds = append(preds, "pk = '"+pick(p.gen, genPartitions)+"'")
	}

	for range p.intn(3) {
		preds = append(preds, p.predicate())
	}

	if len(preds) == 0 {
		return ""
	}

	return " WHERE " + strings.Join(preds, pick(p.gen, []string{" AND ", " AND ", " OR "}))
}

func (p *pq) predicate() string {
	switch p.intn(8) {
	case 0:
		return p.ppath() + " " + pick(p.gen, comparators) + " " + p.literal(0)
	case 1:
		return "sk BETWEEN " + p.literal(0) + " AND " + p.literal(0)
	case 2:
		return "sk IN [" + p.literal(0) + ", " + p.literal(0) + "]"
	case 3:
		return p.ppath() + pick(p.gen, []string{" IS MISSING", " IS NOT MISSING", " IS NULL", " IS NOT NULL"})
	case 4:
		return pick(p.gen, []string{"begins_with", "contains"}) + "(" + p.ppath() + ", " + p.literal(0) + ")"
	case 5:
		return "attribute_type(" + p.ppath() + ", '" + pick(p.gen, typeCodes) + "')"
	case 6:
		return "size(" + p.ppath() + ") > " + p.literal(0)
	default:
		return "NOT " + p.ppath() + " = " + p.literal(0)
	}
}

// selectStatement reads the fixed table or its global index.
func (p *pq) selectStatement() string {
	proj := "*"
	if p.percent(50) {
		paths := make([]string, 1, maxPathSteps+1)
		paths[0] = p.ppath()

		for range p.intn(maxPathSteps) {
			paths = append(paths, p.ppath())
		}

		proj = strings.Join(paths, ", ")
	}

	from := pick(p.gen, []string{`"gen"`, `"gen"`, `"gen"`, `"gen"."byColor"`, `gen`, `"missing"`})

	return "SELECT " + proj + " FROM " + from + p.where()
}

// keyWhere is the WHERE clause naming the case's scratch item, missing its
// sort key now and then.
func keyWhere(p *pq, seed uint64) string {
	where := " WHERE pk = '" + partiqlKey + "'"
	if !p.percent(10) {
		where += " AND sk = " + strconv.FormatUint(seed, 10)
	}

	return where
}

// insertStatement is an INSERT of the case's scratch item, missing its sort
// key now and then. Only the part after the key is broken, so a broken
// statement never names another seed's item.
func (p *pq) insertStatement(seed uint64) string {
	var b strings.Builder

	key := `INSERT INTO "` + scratchTable + `" VALUE {'pk': '` + partiqlKey + "'"
	if !p.percent(10) {
		key += ", 'sk': " + strconv.FormatUint(seed, 10)
	}

	for range p.intn(3) {
		b.WriteString(", '" + pick(p.gen, topAttrs[2:]) + "': " + p.literal(0))
	}

	b.WriteString("}")

	return key + p.breakText(b.String())
}

// updateStatement is an UPDATE of the case's scratch item. Only the part
// before the key clause is broken.
func (p *pq) updateStatement(seed uint64) string {
	var b strings.Builder

	b.WriteString(`UPDATE "` + scratchTable + `"`)

	for range p.intn(2) + 1 {
		b.WriteString(" SET " + p.ppath() + " = ")

		switch p.intn(4) {
		case 0:
			b.WriteString(p.ppath() + " + " + p.literal(0))
		case 1:
			b.WriteString("list_append(" + p.ppath() + ", " + p.literal(0) + ")")
		case 2:
			b.WriteString(pick(p.gen, []string{"set_add", "set_delete"}) + "(" + p.ppath() + ", " + p.literal(0) + ")")
		default:
			b.WriteString(p.literal(0))
		}
	}

	if p.percent(30) {
		b.WriteString(" REMOVE " + p.ppath())
	}

	return p.breakText(b.String()) + keyWhere(p, seed)
}

// partiqlCase runs one generated statement. A read goes to the fixed table;
// a write goes to the scratch item of the case's seed, which setup writes
// (except before an INSERT, half the time) and teardown deletes.
func partiqlCase(seed uint64) *Case {
	const lang = "partiql"

	// The statement kind is the seed's, so setup and body agree without
	// sharing a gen: 0-4 select, 5-6 insert, 7-8 update, 9 delete.
	kind := seed % 10
	write := kind >= 5
	key := func() item { return item{"pk": str(partiqlKey), "sk": num(strconv.FormatUint(seed, 10))} }

	c := &Case{Name: genName(lang, seed), Seed: seed, Body: func(ctx context.Context, s *Session) {
		p := &pq{gen: newGen(lang, seed)}

		var stmt string

		switch {
		case kind < 5:
			stmt = p.breakText(p.selectStatement())
		case kind < 7:
			stmt = p.insertStatement(seed)
		case kind < 9:
			stmt = p.updateStatement(seed)
		default:
			stmt = p.breakText(`DELETE FROM "`+scratchTable+`"`) + keyWhere(p, seed)
		}

		in := &dynamodb.ExecuteStatementInput{Statement: aws.String(stmt), Parameters: p.params}
		if !write && p.percent(20) {
			in.Limit = aws.Int32(int32(p.intn(4))) //nolint:gosec // a small count
		}

		_, _ = call(ctx, s, "ExecuteStatement", in, s.side.ddb().ExecuteStatement)
	}}

	if write {
		if kind >= 7 || seed%20 < 10 {
			c.Setup = func(ctx context.Context, s *Session) {
				it := genItems()[seed%genSorts]
				maps.Copy(it, key())
				putItem(ctx, s, scratchTable, it)
			}
		}

		c.Teardown = func(ctx context.Context, s *Session) { deleteItem(ctx, s, scratchTable, key()) }
	}

	return c
}
