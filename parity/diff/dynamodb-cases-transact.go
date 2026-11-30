//nolint:funlen,mnd // case data: limits, counts and keys are inputs under test; case lists grow with cases
package main

import (
	"context"
	"fmt"
	"hash/fnv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// transactWrite runs a TransactWriteItems built against the case's table. A
// request without a ClientRequestToken gets one from the table and the call's
// place in the case: the SDK would fill a random one, and the two sides'
// requests would differ.
func transactWrite(build func(table string) *dynamodb.TransactWriteItemsInput) step {
	return func(ctx context.Context, s *Session, table string) {
		in := build(table)
		if in.ClientRequestToken == nil {
			h := fnv.New64a()
			_, _ = h.Write([]byte(table))
			in.ClientRequestToken = aws.String(fmt.Sprintf("%016x-%d", h.Sum64(), len(s.calls)))
		}

		_, _ = call(ctx, s, "TransactWriteItems", in, s.side.ddb.TransactWriteItems)
	}
}

func transactGet(build func(table string) *dynamodb.TransactGetItemsInput) step {
	return func(ctx context.Context, s *Session, table string) {
		_, _ = call(ctx, s, "TransactGetItems", build(table), s.side.ddb.TransactGetItems)
	}
}

func txPut(table string, it item) types.TransactWriteItem {
	return types.TransactWriteItem{Put: &types.Put{TableName: aws.String(table), Item: it}}
}

func txCheck(table string, k item, expr string) types.TransactWriteItem {
	return types.TransactWriteItem{ConditionCheck: &types.ConditionCheck{
		TableName: aws.String(table), Key: k, ConditionExpression: aws.String(expr),
		ReturnValuesOnConditionCheckFailure: types.ReturnValuesOnConditionCheckFailureAllOld,
	}}
}

func txUpdate(table string, k item, expr string, vals map[string]types.AttributeValue) types.TransactWriteItem {
	return types.TransactWriteItem{Update: &types.Update{
		TableName: aws.String(table), Key: k, UpdateExpression: aws.String(expr), ExpressionAttributeValues: vals,
	}}
}

func txDelete(table string, k item) types.TransactWriteItem {
	return types.TransactWriteItem{Delete: &types.Delete{TableName: aws.String(table), Key: k}}
}

func txItems(items ...types.TransactWriteItem) *dynamodb.TransactWriteItemsInput {
	return &dynamodb.TransactWriteItemsInput{
		TransactItems: items, ReturnConsumedCapacity: types.ReturnConsumedCapacityTotal,
	}
}

// manyPuts is a transaction of n puts on distinct keys.
func manyPuts(table string, n int) *dynamodb.TransactWriteItemsInput {
	items := make([]types.TransactWriteItem, n)
	for i := range items {
		items[i] = txPut(table, key("many", i))
	}

	return txItems(items...)
}

// transactionCases cover the conflicts inside one transaction (two actions on
// one item), failed conditions with their cancellation reasons, the 100-action
// limit, idempotency tokens and transactional reads.
func transactionCases() []*Case {
	const maxActions = 100

	k1, k2, k3 := key("t", 1), key("t", 2), key("t", 3)
	items := []item{withAttrs(k1, "n", num("1")), withAttrs(k2, "n", num("2"))}

	return []*Case{
		sequence("dynamodb/transact/write", pkSk, items,
			transactWrite(func(t string) *dynamodb.TransactWriteItemsInput {
				return txItems(txPut(t, withAttrs(k3, "n", num("3"))),
					txUpdate(t, k1, "SET n = n + :one", values(":one", num("1"))), txDelete(t, k2))
			}),
			transactWrite(func(t string) *dynamodb.TransactWriteItemsInput {
				return txItems(txPut(t, k1), txUpdate(t, k1, "SET n = :n", values(":n", num("9"))))
			}),
			transactWrite(func(t string) *dynamodb.TransactWriteItemsInput {
				return txItems(txCheck(t, k1, "attribute_exists(pk)"), txDelete(t, k1))
			}),
			transactWrite(func(t string) *dynamodb.TransactWriteItemsInput {
				return txItems(txCheck(t, k1, "n = :zero"), txPut(t, k2), txCheck(t, k3, "attribute_not_exists(pk)"))
			}),
			transactWrite(func(t string) *dynamodb.TransactWriteItemsInput {
				check := txCheck(t, k1, "n = :zero")
				check.ConditionCheck.ExpressionAttributeValues = values(":zero", num("0"))

				return txItems(check, txPut(t, k2), txCheck(t, k3, "attribute_not_exists(pk)"))
			}),
			transactWrite(func(t string) *dynamodb.TransactWriteItemsInput {
				return txItems(txUpdate(t, k1, "SET pk = :x", values(":x", str("moved"))))
			}),
			transactWrite(func(t string) *dynamodb.TransactWriteItemsInput {
				return txItems(txPut(t, k1), txPut("no-such-table", k1))
			}),
			transactWrite(func(string) *dynamodb.TransactWriteItemsInput { return txItems() }),
			transactWrite(func(t string) *dynamodb.TransactWriteItemsInput { return manyPuts(t, maxActions) }),
			transactWrite(func(t string) *dynamodb.TransactWriteItemsInput { return manyPuts(t, maxActions+1) }),
			transactWrite(func(t string) *dynamodb.TransactWriteItemsInput {
				return txItems(types.TransactWriteItem{Put: &types.Put{TableName: aws.String(t), Item: k1}, Delete: &types.Delete{
					TableName: aws.String(t), Key: k1,
				}})
			})),
		sequence("dynamodb/transact/token", pkSk, items, tokenSteps(k1, k2)...),
		sequence("dynamodb/transact/get", pkSk, items,
			transactGet(func(t string) *dynamodb.TransactGetItemsInput {
				return &dynamodb.TransactGetItemsInput{TransactItems: []types.TransactGetItem{
					{Get: &types.Get{TableName: aws.String(t), Key: k1}},
					{Get: &types.Get{TableName: aws.String(t), Key: k3, ProjectionExpression: aws.String("n")}},
					{Get: &types.Get{TableName: aws.String(t), Key: k2, ProjectionExpression: aws.String("pk, n")}},
				}, ReturnConsumedCapacity: types.ReturnConsumedCapacityTotal}
			}),
			transactGet(func(t string) *dynamodb.TransactGetItemsInput {
				return &dynamodb.TransactGetItemsInput{TransactItems: []types.TransactGetItem{
					{Get: &types.Get{TableName: aws.String(t), Key: k1}},
					{Get: &types.Get{TableName: aws.String("no-such-table"), Key: k1}},
				}}
			}),
			transactGet(func(t string) *dynamodb.TransactGetItemsInput {
				return &dynamodb.TransactGetItemsInput{TransactItems: []types.TransactGetItem{
					{Get: &types.Get{TableName: aws.String(t), Key: item{"pk": str("t")}}},
				}}
			}),
			transactGet(func(t string) *dynamodb.TransactGetItemsInput {
				gets := make([]types.TransactGetItem, maxActions+1)
				for i := range gets {
					gets[i] = types.TransactGetItem{Get: &types.Get{TableName: aws.String(t), Key: key("t", i)}}
				}

				return &dynamodb.TransactGetItemsInput{TransactItems: gets}
			})),
	}
}

// tokenSteps replay a transaction with its ClientRequestToken, then reuse the
// token for a different transaction.
func tokenSteps(k1, k2 item) []step {
	withToken := func(token string, in *dynamodb.TransactWriteItemsInput) *dynamodb.TransactWriteItemsInput {
		in.ClientRequestToken = aws.String(token)

		return in
	}

	first := func(t string) *dynamodb.TransactWriteItemsInput {
		return withToken("token-1", txItems(txUpdate(t, k1, "SET n = n + :one", values(":one", num("1")))))
	}

	return []step{
		transactWrite(first),
		transactWrite(first),
		get(k1),
		transactWrite(func(t string) *dynamodb.TransactWriteItemsInput {
			return withToken("token-1", txItems(txUpdate(t, k2, "SET n = n + :one", values(":one", num("1")))))
		}),
		transactWrite(func(t string) *dynamodb.TransactWriteItemsInput {
			return withToken("", txItems(txPut(t, k2)))
		}),
	}
}
