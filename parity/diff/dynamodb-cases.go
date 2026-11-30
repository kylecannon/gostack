//nolint:funlen,goconst,mnd // case data: limits, counts and keys are inputs under test; case lists grow with cases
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

// maxPages bounds a paging loop, so two servers that never stop paging still
// end the case.
const maxPages = 40

// tableCase is a hand-written case with a table of its own: setup creates it
// with create and writes items, teardown deletes it.
func tableCase(
	name string, create func(table string) *dynamodb.CreateTableInput, items []item,
	body func(ctx context.Context, s *Session, table string),
) *Case {
	table := tableName(name)

	return &Case{
		Name: name,
		Setup: func(ctx context.Context, s *Session) {
			createTable(ctx, s, create(table))

			for _, it := range items {
				putItem(ctx, s, table, it)
			}
		},
		Body:     func(ctx context.Context, s *Session) { body(ctx, s, table) },
		Teardown: func(ctx context.Context, s *Session) { deleteTable(ctx, s, table) },
	}
}

// pkSk is the hash-and-range table most cases use.
func pkSk(table string) *dynamodb.CreateTableInput { return tableInput(table, "pk:S", "sk:N") }

func key(pk string, sk int) item { return item{"pk": str(pk), "sk": num(strconv.Itoa(sk))} }

// withAttrs copies an item and adds attributes.
func withAttrs(it item, kv ...any) item {
	out := make(item, len(it)+len(kv)/2)
	maps.Copy(out, it)

	for i := 0; i+1 < len(kv); i += 2 {
		name, _ := kv[i].(string)
		v, _ := kv[i+1].(types.AttributeValue)
		out[name] = v
	}

	return out
}

// queryPages queries page by page, each call recorded, until a page carries
// no LastEvaluatedKey.
func queryPages(ctx context.Context, s *Session, build func() *dynamodb.QueryInput) {
	var start item

	for range maxPages {
		in := build()
		in.ExclusiveStartKey = start

		out, err := call(ctx, s, "Query", in, s.side.ddb.Query)
		if err != nil || len(out.LastEvaluatedKey) == 0 {
			return
		}

		start = out.LastEvaluatedKey
	}
}

func scanPages(ctx context.Context, s *Session, build func() *dynamodb.ScanInput) {
	var start item

	for range maxPages {
		in := build()
		in.ExclusiveStartKey = start

		out, err := call(ctx, s, "Scan", in, s.side.ddb.Scan)
		if err != nil || len(out.LastEvaluatedKey) == 0 {
			return
		}

		start = out.LastEvaluatedKey
	}
}

func values(kv ...any) map[string]types.AttributeValue { return withAttrs(nil, kv...) }

// handWritten is DynamoDB's hand-written corpus.
func handWritten() []*Case {
	var out []*Case

	for _, group := range [][]*Case{
		paginationCases(), indexCases(), setCases(), numberCases(), nestedCases(),
		legacyCases(), batchCases(), transactionCases(),
	} {
		out = append(out, group...)
	}

	return out
}

// pageItems are ten items in partition p and three in q.
func pageItems() []item {
	var out []item

	for sk := 1; sk <= 10; sk++ {
		out = append(out, withAttrs(key("p", sk), "v", num(strconv.Itoa(sk*sk)), "odd", boolv(sk%2 == 1)))
	}

	for sk := 1; sk <= 3; sk++ {
		out = append(out, withAttrs(key("q", sk), "v", num(strconv.Itoa(sk))))
	}

	return out
}

// megabyteItems are fourteen 100 KB items in partition r, so a page ends at
// the 1 MB boundary.
func megabyteItems() []item {
	const count, size = 14, 100 * 1024

	out := make([]item, 0, count)
	for sk := 1; sk <= count; sk++ {
		out = append(out, largeItem(key("r", sk), size))
	}

	return out
}

// paginationCases cover every Limit from 1 to past the partition's size,
// forward and backward, filtered pages, COUNT pages, start keys that name no
// item or another partition, parallel scan segments and the 1 MB page.
func paginationCases() []*Case {
	const partition = 10

	var out []*Case

	items := pageItems()

	for limit := 1; limit <= partition+1; limit++ {
		for _, forward := range []bool{true, false} {
			name := "dynamodb/pagination/query-limit-" + strconv.Itoa(limit)
			if !forward {
				name += "-backward"
			}

			out = append(out, tableCase(name, pkSk, items, func(ctx context.Context, s *Session, table string) {
				queryPages(ctx, s, func() *dynamodb.QueryInput {
					return &dynamodb.QueryInput{
						TableName: aws.String(table), KeyConditionExpression: aws.String("pk = :p"),
						ExpressionAttributeValues: values(":p", str("p")), Limit: aws.Int32(int32(limit)), //nolint:gosec // small
						ScanIndexForward: aws.Bool(forward), ReturnConsumedCapacity: types.ReturnConsumedCapacityTotal,
					}
				})
			}))
		}
	}

	for _, limit := range []int{1, 4, 13, 14, 27, 28} {
		out = append(out, tableCase("dynamodb/pagination/scan-limit-"+strconv.Itoa(limit), pkSk, items,
			func(ctx context.Context, s *Session, table string) {
				scanPages(ctx, s, func() *dynamodb.ScanInput {
					return &dynamodb.ScanInput{
						TableName: aws.String(table), Limit: aws.Int32(int32(limit)), //nolint:gosec // small
						ProjectionExpression: aws.String("pk, sk"), ReturnConsumedCapacity: types.ReturnConsumedCapacityTotal,
					}
				})
			}))
	}

	return append(out, paginationEdgeCases(items)...)
}

func paginationEdgeCases(items []item) []*Case {
	pQuery := func(table string) *dynamodb.QueryInput {
		return &dynamodb.QueryInput{
			TableName: aws.String(table), KeyConditionExpression: aws.String("pk = :p"),
			ExpressionAttributeValues: values(":p", str("p")),
		}
	}

	return []*Case{
		tableCase("dynamodb/pagination/filtered-limit-3", pkSk, items,
			func(ctx context.Context, s *Session, table string) {
				queryPages(ctx, s, func() *dynamodb.QueryInput {
					in := pQuery(table)
					in.FilterExpression, in.Limit = aws.String("odd = :t"), aws.Int32(3)
					in.ExpressionAttributeValues[":t"] = boolv(true)

					return in
				})
			}),
		tableCase("dynamodb/pagination/count-limit-4", pkSk, items,
			func(ctx context.Context, s *Session, table string) {
				queryPages(ctx, s, func() *dynamodb.QueryInput {
					in := pQuery(table)
					in.Select, in.Limit = types.SelectCount, aws.Int32(4)

					return in
				})
			}),
		tableCase("dynamodb/pagination/start-between-items", pkSk, items,
			func(ctx context.Context, s *Session, table string) {
				queryPages(ctx, s, func() *dynamodb.QueryInput {
					in := pQuery(table)
					in.Limit = aws.Int32(3)

					return in
				})

				in := pQuery(table)
				in.ExclusiveStartKey = item{"pk": str("p"), "sk": num("5.5")}
				_, _ = call(ctx, s, "Query", in, s.side.ddb.Query)
			}),
		tableCase("dynamodb/pagination/start-other-partition", pkSk, items,
			func(ctx context.Context, s *Session, table string) {
				in := pQuery(table)
				in.ExclusiveStartKey = key("q", 1)
				_, _ = call(ctx, s, "Query", in, s.side.ddb.Query)

				in = pQuery(table)
				in.ExclusiveStartKey = item{"pk": str("p")}
				_, _ = call(ctx, s, "Query", in, s.side.ddb.Query)
			}),
		tableCase("dynamodb/pagination/limit-zero", pkSk, items,
			func(ctx context.Context, s *Session, table string) {
				in := pQuery(table)
				in.Limit = aws.Int32(0)
				_, _ = call(ctx, s, "Query", in, s.side.ddb.Query)
				scan := &dynamodb.ScanInput{TableName: aws.String(table), Limit: aws.Int32(-1)}
				_, _ = call(ctx, s, "Scan", scan, s.side.ddb.Scan)
			}),
		tableCase("dynamodb/pagination/one-megabyte", pkSk, megabyteItems(),
			func(ctx context.Context, s *Session, table string) {
				queryPages(ctx, s, func() *dynamodb.QueryInput {
					return &dynamodb.QueryInput{
						TableName: aws.String(table), KeyConditionExpression: aws.String("pk = :r"),
						ExpressionAttributeValues: values(":r", str("r")), ProjectionExpression: aws.String("sk"),
						ReturnConsumedCapacity: types.ReturnConsumedCapacityTotal,
					}
				})
			}),
		tableCase("dynamodb/pagination/parallel-scan", pkSk, items,
			func(ctx context.Context, s *Session, table string) {
				for segment := range 3 {
					scanPages(ctx, s, func() *dynamodb.ScanInput {
						return &dynamodb.ScanInput{
							TableName: aws.String(table), TotalSegments: aws.Int32(2),
							Segment: aws.Int32(int32(segment)), //nolint:gosec // segment is below 3
							Limit:   aws.Int32(5), ProjectionExpression: aws.String("pk, sk"),
						}
					})
				}
			}),
	}
}

// indexTable has a global index of each projection type and two local ones.
func indexTable(table string) *dynamodb.CreateTableInput {
	in := pkSk(table)
	withGSI(in, "gAll", projAll(), "g:S", "r:N")
	withGSI(in, "gKeys", projKeys(), "g:S", "r:N")
	withGSI(in, "gInc", projInclude("x"), "g:S", "r:N")
	withLSI(in, "lKeys", projKeys(), "r:N")
	withLSI(in, "lInc", projInclude("x"), "r:N")

	return in
}

func indexItems() []item {
	var out []item

	for sk := 1; sk <= 6; sk++ {
		n := strconv.Itoa(sk)
		it := withAttrs(key("p", sk), "r", num(strconv.Itoa(10-sk)), "x", str("x"+n), "y", num(n))
		if sk != 3 {
			it["g"] = str([]string{"red", "blue"}[sk%2])
		}

		out = append(out, it)
	}

	return out
}

// indexCases query and scan each index with each Select and a projection,
// on a table where one item is missing the global index key (sparse).
func indexCases() []*Case {
	indexes := []struct{ name, hash, hashValue string }{
		{"gAll", "g", "red"}, {"gKeys", "g", "red"}, {"gInc", "g", "blue"}, {"lKeys", "pk", "p"}, {"lInc", "pk", "p"},
	}

	selects := append([]types.Select{""}, types.SelectAllAttributes.Values()...)
	out := make([]*Case, 0, len(indexes)*len(selects))

	for _, idx := range indexes {
		for _, sel := range selects {
			name := "dynamodb/index/" + idx.name + "-" + strings.ToLower(string(sel))
			if sel == "" {
				name += "default"
			}

			out = append(out, tableCase(name, indexTable, indexItems(), func(ctx context.Context, s *Session, table string) {
				in := &dynamodb.QueryInput{
					TableName: aws.String(table), IndexName: aws.String(idx.name), Select: sel,
					KeyConditionExpression:    aws.String(idx.hash + " = :h AND r > :r"),
					ExpressionAttributeValues: values(":h", str(idx.hashValue), ":r", num("3")),
					ReturnConsumedCapacity:    types.ReturnConsumedCapacityIndexes,
				}
				if sel == types.SelectSpecificAttributes {
					in.ProjectionExpression = aws.String("x, y, sk")
				}

				_, _ = call(ctx, s, "Query", in, s.side.ddb.Query)
				_, _ = call(ctx, s, "Scan", &dynamodb.ScanInput{
					TableName: aws.String(table), IndexName: aws.String(idx.name), Select: sel,
				}, s.side.ddb.Scan)
			}))
		}
	}

	return append(out, tableCase("dynamodb/index/describe", indexTable, indexItems(),
		func(ctx context.Context, s *Session, table string) {
			describe := &dynamodb.DescribeTableInput{TableName: aws.String(table)}
			_, _ = call(ctx, s, "DescribeTable", describe, s.side.ddb.DescribeTable)
		}))
}
