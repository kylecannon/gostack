package main

import (
	"context"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// step is one call of a sequence case, built against the case's table.
type step func(ctx context.Context, s *Session, table string)

// sequence is a table case that runs its steps in order.
func sequence(name string, create func(string) *dynamodb.CreateTableInput, items []item, steps ...step) *Case {
	return tableCase(name, create, items, func(ctx context.Context, s *Session, table string) {
		for _, st := range steps {
			st(ctx, s, table)
		}
	})
}

func get(k item, opts ...func(*dynamodb.GetItemInput)) step {
	return func(ctx context.Context, s *Session, table string) {
		in := &dynamodb.GetItemInput{TableName: aws.String(table), Key: k}
		for _, o := range opts {
			o(in)
		}

		_, _ = call(ctx, s, "GetItem", in, s.side.ddb().GetItem)
	}
}

func put(it item, opts ...func(*dynamodb.PutItemInput)) step {
	return func(ctx context.Context, s *Session, table string) {
		in := &dynamodb.PutItemInput{TableName: aws.String(table), Item: it}
		for _, o := range opts {
			o(in)
		}

		_, _ = call(ctx, s, "PutItem", in, s.side.ddb().PutItem)
	}
}

// update runs an UpdateItem with an expression and ReturnValues ALL_NEW.
func update(k item, expr string, vals map[string]types.AttributeValue, opts ...func(*dynamodb.UpdateItemInput)) step {
	return func(ctx context.Context, s *Session, table string) {
		in := &dynamodb.UpdateItemInput{
			TableName: aws.String(table), Key: k, UpdateExpression: aws.String(expr),
			ExpressionAttributeValues: vals, ReturnValues: types.ReturnValueAllNew,
		}
		for _, o := range opts {
			o(in)
		}

		_, _ = call(ctx, s, "UpdateItem", in, s.side.ddb().UpdateItem)
	}
}

func scan(opts ...func(*dynamodb.ScanInput)) step {
	return func(ctx context.Context, s *Session, table string) {
		in := &dynamodb.ScanInput{TableName: aws.String(table)}
		for _, o := range opts {
			o(in)
		}

		_, _ = call(ctx, s, "Scan", in, s.side.ddb().Scan)
	}
}

func query(opts ...func(*dynamodb.QueryInput)) step {
	return func(ctx context.Context, s *Session, table string) {
		in := &dynamodb.QueryInput{TableName: aws.String(table)}
		for _, o := range opts {
			o(in)
		}

		_, _ = call(ctx, s, "Query", in, s.side.ddb().Query)
	}
}

// setCases put, read, add to and delete from every set type, and the sets
// DynamoDB refuses: empty, with duplicates, of mixed types.
func setCases() []*Case {
	k := key("s", 1)
	base := withAttrs(k, "ss", strSet("a", "b", "c"), "ns", numSet("1", "2.5", "-3"), "bs", binSet([]byte{1}, []byte{2}))

	return []*Case{
		sequence("dynamodb/sets/round-trip", pkSk, []item{base}, get(k)),
		sequence("dynamodb/sets/refused", pkSk, nil,
			put(withAttrs(k, "ss", strSet())), put(withAttrs(k, "ss", strSet("a", "a"))),
			put(withAttrs(k, "ns", numSet("1", "1.0"))), put(withAttrs(k, "ns", numSet("x"))),
			put(withAttrs(k, "bs", binSet([]byte{1}, []byte{1}))), put(withAttrs(k, "ss", strSet("")))),
		sequence("dynamodb/sets/add-delete", pkSk, []item{base},
			update(k, "ADD ss :a", values(":a", strSet("d", "a"))),
			update(k, "ADD ns :n", values(":n", numSet("10"))),
			update(k, "ADD newset :a", values(":a", strSet("z"))),
			update(k, "DELETE ss :a", values(":a", strSet("a", "b", "c", "d"))),
			update(k, "DELETE ns :n", values(":n", numSet("1"))),
			update(k, "DELETE missing :a", values(":a", strSet("q"))),
			update(k, "ADD ns :a", values(":a", strSet("x"))),
			update(k, "DELETE bs :n", values(":n", numSet("1"))),
			update(k, "ADD ss :e", values(":e", strSet())),
			update(k, "SET ss = :s", values(":s", strSet("only")))),
		sequence("dynamodb/sets/conditions", pkSk, []item{base},
			scan(func(in *dynamodb.ScanInput) {
				in.FilterExpression = aws.String("contains(ss, :a) AND size(ns) = :three")
				in.ExpressionAttributeValues = values(":a", str("b"), ":three", num("3"))
			}),
			scan(func(in *dynamodb.ScanInput) {
				in.FilterExpression = aws.String("ss = :set")
				in.ExpressionAttributeValues = values(":set", strSet("c", "b", "a"))
			}),
			scan(func(in *dynamodb.ScanInput) {
				in.FilterExpression = aws.String("contains(ns, :n)")
				in.ExpressionAttributeValues = values(":n", num("2.50"))
			})),
	}
}

// edgeNumbers are numbers at and past DynamoDB's limits and in every form a
// client may write one.
var edgeNumbers = []string{
	"0", "-0", "0.0", "1.0", "1E+2", "1e-2", "00012", "12.3400", "-1.5e10", "+5", ".5", "5.",
	"12345678901234567890123456789012345678", "123456789012345678901234567890123456789",
	"1234567890123456789012345678901234567800000",
	"0.000000000000000000000000000000000000012345678901234567890123456789012345678",
	"9.9999999999999999999999999999999999999E+125", "1E+126", "-9.9999999999999999999999999999999999999E+125",
	"1E-130", "1E-131", "-1E-130", "", " 1", "1 ", "NaN", "Infinity", "-Infinity", "0x10", "1e", "-", "1e1000",
}

// numberCases write each edge number as an attribute and as a key, read them
// back and do arithmetic at the precision limit.
func numberCases() []*Case {
	out := make([]*Case, 0, len(edgeNumbers)+1)

	for i, n := range edgeNumbers {
		k := item{"n": num(n)}
		out = append(out, sequence("dynamodb/numbers/"+strconv.Itoa(i), func(table string) *dynamodb.CreateTableInput {
			return tableInput(table, "n:N")
		}, nil, put(withAttrs(k, "v", num(n), "set", numSet(n, "7"))), get(k), scan()))
	}

	k := key("n", 1)

	big := []item{withAttrs(k, "v", num("99999999999999999999999999999999999999"))}

	return append(out, sequence("dynamodb/numbers/arithmetic", pkSk, big,
		update(k, "SET v = v + :one", values(":one", num("1"))),
		update(k, "SET v = v - :tiny", values(":tiny", num("0.1"))),
		update(k, "SET w = :a + :b", values(":a", num("1E+125"), ":b", num("9E+125"))),
		update(k, "SET w = :a - :b", values(":a", num("0.5"), ":b", num("0.25"))),
		update(k, "ADD v :neg", values(":neg", num("-99999999999999999999999999999999999999"))),
		update(k, "SET s = :s + :one", values(":s", str("x"), ":one", num("1")))))
}

// nestedCases read, write and remove paths into maps and lists, past the
// end of a list, through a missing map, and at the 32-level depth limit.
func nestedCases() []*Case {
	k := key("n", 1)
	nested := withAttrs(k,
		"m", doc(item{"a": doc(item{"b": list(num("1"), doc(item{"c": str("x")}), str("three"))})}),
		"l", list(str("zero"), list(num("1"), num("2")), doc(item{"k": str("v")})))

	deep := str("leaf")
	for range 32 {
		deep = doc(item{"d": deep})
	}

	return []*Case{
		sequence("dynamodb/nested/update", pkSk, []item{nested},
			update(k, "SET m.a.b[1].c = :v", values(":v", str("y"))),
			update(k, "SET m.a.b[10] = :v", values(":v", str("appended"))),
			update(k, "SET m.missing.x = :v", values(":v", str("z"))),
			update(k, "REMOVE m.a.b[0], l[1][0]", nil),
			update(k, "REMOVE l[10]", nil),
			update(k, "SET l[0] = :v, l[2].k = :w", values(":v", num("0"), ":w", str("w"))),
			update(k, "SET l = list_append(l, :more)", values(":more", list(str("end")))),
			update(k, "SET l = list_append(:more, l)", values(":more", list(str("start")))),
			update(k, "SET m.a = :v, m.a.b = :v", values(":v", str("overlap"))),
			update(k, "SET m.a.b[0].x = :v", values(":v", str("not a map"))),
			update(k, "SET #m.#a = if_not_exists(#m.#a, :v)", values(":v", str("kept")), func(in *dynamodb.UpdateItemInput) {
				in.ExpressionAttributeNames = map[string]string{"#m": "m", "#a": "a"}
			})),
		sequence("dynamodb/nested/projection", pkSk, []item{nested},
			get(k, func(in *dynamodb.GetItemInput) { in.ProjectionExpression = aws.String("m.a.b[1].c, l[0], l[1][1]") }),
			get(k, func(in *dynamodb.GetItemInput) { in.ProjectionExpression = aws.String("m.a, m.a.b") }),
			get(k, func(in *dynamodb.GetItemInput) { in.ProjectionExpression = aws.String("l[5], m.none.x") }),
			get(k, func(in *dynamodb.GetItemInput) { in.ProjectionExpression = aws.String("l[0].x, m[0]") })),
		sequence("dynamodb/nested/depth", pkSk, nil,
			put(withAttrs(k, "deep", deep)),
			put(withAttrs(k, "deep", doc(item{"d": deep}))),
			get(k)),
	}
}

// itemSize is 400 KB, DynamoDB's item size limit, in bytes.
const itemSize = 400 * 1024

// bigItems near-limit items are over 16 MB, BatchGetItem's response limit.
const bigItems = 45

// largeItem is an item of about size bytes.
func largeItem(k item, size int) item {
	return withAttrs(k, "blob", str(strings.Repeat("x", size)))
}
