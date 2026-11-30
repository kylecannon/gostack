//nolint:funlen,goconst,mnd // case data: limits, counts and keys are inputs under test; case lists grow with cases
package main

import (
	"context"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// cond is a legacy Condition.
func cond(op types.ComparisonOperator, vals ...types.AttributeValue) types.Condition {
	return types.Condition{ComparisonOperator: op, AttributeValueList: vals}
}

func expected(op types.ComparisonOperator, vals ...types.AttributeValue) types.ExpectedAttributeValue {
	return types.ExpectedAttributeValue{ComparisonOperator: op, AttributeValueList: vals}
}

// legacyCases use the parameters that came before expressions:
// AttributesToGet, Expected, ConditionalOperator, KeyConditions, QueryFilter,
// ScanFilter and AttributeUpdates, alone and mixed with an expression.
func legacyCases() []*Case {
	k := key("l", 1)
	base := withAttrs(k, "a", str("apple"), "n", num("5"), "ss", strSet("x", "y"))
	items := []item{base, withAttrs(key("l", 2), "a", str("banana"), "n", num("7")), withAttrs(key("l", 3), "n", num("9"))}

	putExpected := func(exp map[string]types.ExpectedAttributeValue, op types.ConditionalOperator) step {
		return put(base, func(in *dynamodb.PutItemInput) { in.Expected, in.ConditionalOperator = exp, op })
	}

	ops := []struct {
		op   types.ComparisonOperator
		vals []types.AttributeValue
	}{
		{types.ComparisonOperatorEq, []types.AttributeValue{str("apple")}},
		{types.ComparisonOperatorNe, []types.AttributeValue{str("apple")}},
		{types.ComparisonOperatorLt, []types.AttributeValue{str("b")}},
		{types.ComparisonOperatorBeginsWith, []types.AttributeValue{str("ap")}},
		{types.ComparisonOperatorIn, []types.AttributeValue{str("pear"), str("apple")}},
		{types.ComparisonOperatorBetween, []types.AttributeValue{str("a"), str("b")}},
		{types.ComparisonOperatorNotNull, nil},
		{types.ComparisonOperatorNull, nil},
		{types.ComparisonOperatorContains, []types.AttributeValue{str("ppl")}},
		{types.ComparisonOperatorNotContains, []types.AttributeValue{str("x")}},
		{types.ComparisonOperatorEq, nil},
		{types.ComparisonOperatorBetween, []types.AttributeValue{str("b"), str("a")}},
		{types.ComparisonOperatorGt, []types.AttributeValue{num("1")}},
	}

	expectedSteps := make([]step, 0, len(ops)+6)
	for _, o := range ops {
		check := map[string]types.ExpectedAttributeValue{"a": expected(o.op, o.vals...)}
		expectedSteps = append(expectedSteps, putExpected(check, ""))
	}

	expectedSteps = append(expectedSteps,
		putExpected(map[string]types.ExpectedAttributeValue{"a": {Exists: aws.Bool(false)}}, ""),
		putExpected(map[string]types.ExpectedAttributeValue{"zz": {Exists: aws.Bool(false)}}, ""),
		putExpected(map[string]types.ExpectedAttributeValue{"a": {Value: str("apple")}}, ""),
		putExpected(map[string]types.ExpectedAttributeValue{"a": {Exists: aws.Bool(true)}}, ""),
		putExpected(map[string]types.ExpectedAttributeValue{
			"a": {Value: str("nope")}, "n": expected(types.ComparisonOperatorEq, num("5")),
		}, types.ConditionalOperatorOr),
		put(base, func(in *dynamodb.PutItemInput) {
			in.Expected = map[string]types.ExpectedAttributeValue{"a": {Exists: aws.Bool(false)}}
			in.ConditionExpression = aws.String("attribute_exists(a)")
		}))

	return []*Case{
		sequence("dynamodb/legacy/expected", pkSk, items, expectedSteps...),
		sequence("dynamodb/legacy/attributes-to-get", pkSk, items,
			get(k, func(in *dynamodb.GetItemInput) { in.AttributesToGet = []string{"a", "ss", "missing"} }),
			get(k, func(in *dynamodb.GetItemInput) {
				in.AttributesToGet, in.ProjectionExpression = []string{"a"}, aws.String("n")
			}),
			get(k, func(in *dynamodb.GetItemInput) { in.AttributesToGet = []string{"a", "a"} }),
			get(k, func(in *dynamodb.GetItemInput) { in.AttributesToGet = []string{} }),
			scan(func(in *dynamodb.ScanInput) {
				in.AttributesToGet, in.Select = []string{"n"}, types.SelectSpecificAttributes
			}),
			scan(func(in *dynamodb.ScanInput) { in.AttributesToGet, in.Select = []string{"n"}, types.SelectAllAttributes })),
		sequence("dynamodb/legacy/key-conditions", pkSk, items,
			query(func(in *dynamodb.QueryInput) {
				in.KeyConditions = map[string]types.Condition{
					"pk": cond(types.ComparisonOperatorEq, str("l")), "sk": cond(types.ComparisonOperatorBetween, num("1"), num("2")),
				}
			}),
			query(func(in *dynamodb.QueryInput) {
				in.KeyConditions = map[string]types.Condition{"pk": cond(types.ComparisonOperatorEq, str("l"))}
				in.QueryFilter = map[string]types.Condition{
					"n": cond(types.ComparisonOperatorGt, num("5")), "a": cond(types.ComparisonOperatorNotNull),
				}
				in.ConditionalOperator = types.ConditionalOperatorOr
			}),
			query(func(in *dynamodb.QueryInput) {
				in.KeyConditions = map[string]types.Condition{"pk": cond(types.ComparisonOperatorBeginsWith, str("l"))}
			}),
			query(func(in *dynamodb.QueryInput) {
				in.KeyConditions = map[string]types.Condition{"pk": cond(types.ComparisonOperatorEq, str("l"))}
				in.ProjectionExpression = aws.String("a")
			}),
			query(func(in *dynamodb.QueryInput) {
				in.KeyConditions = map[string]types.Condition{"pk": cond(types.ComparisonOperatorEq, str("l"))}
				in.KeyConditionExpression = aws.String("pk = :p")
				in.ExpressionAttributeValues = values(":p", str("l"))
			}),
			scan(func(in *dynamodb.ScanInput) {
				in.ScanFilter = map[string]types.Condition{"n": cond(types.ComparisonOperatorIn, num("5"), num("9"))}
			}),
			scan(func(in *dynamodb.ScanInput) {
				in.ScanFilter = map[string]types.Condition{"n": cond(types.ComparisonOperatorIn)}
			})),
		sequence("dynamodb/legacy/attribute-updates", pkSk, items, legacyUpdateSteps(k)...),
	}
}

func legacyUpdateSteps(k item) []step {
	updates := func(u map[string]types.AttributeValueUpdate) step {
		return func(ctx context.Context, s *Session, table string) {
			in := &dynamodb.UpdateItemInput{
				TableName: aws.String(table), Key: k, AttributeUpdates: u, ReturnValues: types.ReturnValueAllNew,
			}
			_, _ = call(ctx, s, "UpdateItem", in, s.side.ddb.UpdateItem)
		}
	}

	return []step{
		updates(map[string]types.AttributeValueUpdate{"a": {Action: types.AttributeActionPut, Value: str("cherry")}}),
		updates(map[string]types.AttributeValueUpdate{"n": {Action: types.AttributeActionAdd, Value: num("2")}}),
		updates(map[string]types.AttributeValueUpdate{"ss": {Action: types.AttributeActionAdd, Value: strSet("z")}}),
		updates(map[string]types.AttributeValueUpdate{"ss": {Action: types.AttributeActionDelete, Value: strSet("x")}}),
		updates(map[string]types.AttributeValueUpdate{"a": {Action: types.AttributeActionDelete}}),
		updates(map[string]types.AttributeValueUpdate{"a": {Action: types.AttributeActionAdd, Value: str("s")}}),
		updates(map[string]types.AttributeValueUpdate{"pk": {Action: types.AttributeActionPut, Value: str("x")}}),
		updates(map[string]types.AttributeValueUpdate{"new": {Action: types.AttributeActionAdd, Value: numSet("1")}}),
		updates(map[string]types.AttributeValueUpdate{"x": {Value: str("default action")}}),
		update(k, "SET a = :a", values(":a", str("mixed")), func(in *dynamodb.UpdateItemInput) {
			in.AttributeUpdates = map[string]types.AttributeValueUpdate{"n": {Action: types.AttributeActionPut, Value: num("1")}}
		}),
		func(ctx context.Context, s *Session, table string) {
			in := &dynamodb.DeleteItemInput{
				TableName: aws.String(table), Key: k, ReturnValues: types.ReturnValueAllOld,
				Expected: map[string]types.ExpectedAttributeValue{"n": expected(types.ComparisonOperatorGe, num("100"))},
			}
			_, _ = call(ctx, s, "DeleteItem", in, s.side.ddb.DeleteItem)
		},
	}
}

// batchWrite and batchGet are a batch of puts and of gets on one table.
func batchWrite(n int, opts ...func(*dynamodb.BatchWriteItemInput)) step {
	return func(ctx context.Context, s *Session, table string) {
		reqs := make([]types.WriteRequest, n)
		for i := range reqs {
			reqs[i] = types.WriteRequest{PutRequest: &types.PutRequest{Item: withAttrs(key("b", i), "v", num(strconv.Itoa(i)))}}
		}

		in := &dynamodb.BatchWriteItemInput{
			RequestItems:           map[string][]types.WriteRequest{table: reqs},
			ReturnConsumedCapacity: types.ReturnConsumedCapacityTotal,
		}
		for _, o := range opts {
			o(in)
		}

		_, _ = call(ctx, s, "BatchWriteItem", in, s.side.ddb.BatchWriteItem)
	}
}

func batchGet(n int, opts ...func(*dynamodb.BatchGetItemInput)) step {
	return func(ctx context.Context, s *Session, table string) {
		keys := make([]item, n)
		for i := range keys {
			keys[i] = key("b", i)
		}

		in := &dynamodb.BatchGetItemInput{
			RequestItems:           map[string]types.KeysAndAttributes{table: {Keys: keys}},
			ReturnConsumedCapacity: types.ReturnConsumedCapacityTotal,
		}
		for _, o := range opts {
			o(in)
		}

		_, _ = call(ctx, s, "BatchGetItem", in, s.side.ddb.BatchGetItem)
	}
}

// batchCases sit at and past the batch limits: 25 writes, 100 gets, 16 MB
// of response, duplicate keys, an unknown table, an empty request and an item
// over 400 KB.
func batchCases() []*Case {
	const maxWrites, maxGets = 25, 100

	onlyFirst := func(in *dynamodb.BatchWriteItemInput) {
		for t, reqs := range in.RequestItems {
			in.RequestItems[t] = append(reqs, reqs[0])
		}
	}
	putDelete := func(in *dynamodb.BatchWriteItemInput) {
		for t, reqs := range in.RequestItems {
			in.RequestItems[t] = append(reqs, types.WriteRequest{DeleteRequest: &types.DeleteRequest{Key: key("b", 0)}})
		}
	}

	big := make([]item, 0, bigItems)
	for i := range bigItems {
		big = append(big, largeItem(key("big", i), itemSize-1024))
	}

	return []*Case{
		sequence("dynamodb/batch/write-limits", pkSk, nil,
			batchWrite(maxWrites), batchWrite(maxWrites+1), batchWrite(0), batchWrite(2, onlyFirst), batchWrite(2, putDelete),
			batchWrite(1, func(in *dynamodb.BatchWriteItemInput) {
				in.RequestItems["no-such-table"] = in.RequestItems[firstKey(in.RequestItems)]
			}),
			batchWrite(1, func(in *dynamodb.BatchWriteItemInput) {
				for t := range in.RequestItems {
					in.RequestItems[t][0].PutRequest.Item = largeItem(key("b", 0), itemSize+1)
				}
			}),
			batchWrite(1, func(in *dynamodb.BatchWriteItemInput) { in.RequestItems = nil })),
		sequence("dynamodb/batch/get-limits", pkSk, nil,
			batchWrite(maxWrites),
			batchGet(maxGets), batchGet(maxGets+1), batchGet(0),
			batchGet(2, func(in *dynamodb.BatchGetItemInput) {
				for t, ka := range in.RequestItems {
					ka.Keys = append(ka.Keys, ka.Keys[0])
					in.RequestItems[t] = ka
				}
			}),
			batchGet(3, func(in *dynamodb.BatchGetItemInput) {
				for t, ka := range in.RequestItems {
					ka.ProjectionExpression, ka.ConsistentRead = aws.String("v"), aws.Bool(true)
					in.RequestItems[t] = ka
				}

				in.RequestItems["no-such-table"] = types.KeysAndAttributes{Keys: []item{key("b", 0)}}
			})),
		sequence("dynamodb/batch/get-16mb", pkSk, big, func(ctx context.Context, s *Session, table string) {
			keys := make([]item, len(big))
			for i := range keys {
				keys[i] = key("big", i)
			}

			in := &dynamodb.BatchGetItemInput{RequestItems: map[string]types.KeysAndAttributes{table: {Keys: keys}}}

			out, err := call(ctx, s, "BatchGetItem", in, s.side.ddb.BatchGetItem)
			if err == nil && len(out.UnprocessedKeys) > 0 {
				again := &dynamodb.BatchGetItemInput{RequestItems: out.UnprocessedKeys}
				_, _ = call(ctx, s, "BatchGetItem", again, s.side.ddb.BatchGetItem)
			}
		}),
	}
}

// firstKey returns some key of a one-entry map.
func firstKey[V any](m map[string]V) string {
	for k := range m {
		return k
	}

	return ""
}
