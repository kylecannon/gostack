package dynamodb_test

import (
	"testing"
)

// DynamoDB Local's refusal of a path below a key attribute of the table, and
// of an index; the attribute follows.
const (
	msgNested   = "Key attributes must be scalars; list random access '[]' and map lookup '.' are not allowed: "
	nestedTable = msgNested + "Key: "
	nestedIndex = msgNested + "IndexKey: "
)

// Test_nestedKeyPath_refused pins DynamoDB Local's refusal of a document path
// below a key attribute of the table (Key) or of an index (IndexKey), in every
// operation that makes the check, before the condition, the update and the
// Query filter check. The rows are the requests of the differential run
// SQ-245 r4 the LocalStack image refused, on orderTable (pk, sk; local index
// lkk on n; global index gkk on g, n).
func Test_nestedKeyPath_refused(t *testing.T) {
	t.Parallel()

	s := newStack(t)
	s.ok(t, "CreateTable", orderTable)
	s.ok(t, "PutItem", `{"TableName":"hrt","Item":{"pk":{"S":"a"},"sk":{"S":"b"},"g":{"S":"x"},"n":{"N":"1"}}}`)

	const key = `"Key":{"pk":{"S":"a"},"sk":{"S":"b"}}`

	rows := []struct{ name, op, body, message string }{
		{
			"scan filter range key", opScan,
			`{"TableName":"hrt","FilterExpression":"begins_with(sk.l, x[0])"}`, nestedTable + "sk",
		},
		{"scan projection hash key", opScan, `{"TableName":"hrt","ProjectionExpression":"pk[1]"}`, nestedTable + "pk"},
		{
			"scan table key before index key", opScan,
			`{"TableName":"hrt","FilterExpression":"attribute_exists(n.x) AND attribute_exists(sk[0])"}`, nestedTable + "sk",
		},
		{
			"scan local index before global", opScan,
			`{"TableName":"hrt","FilterExpression":"attribute_exists(n.x) AND attribute_exists(g.y)"}`, nestedIndex + "n",
		},
		{"scan global index key", opScan, `{"TableName":"hrt","ProjectionExpression":"g.y"}`, nestedIndex + "g"},
		{"get projection", opGet, `{"TableName":"hrt",` + key + `,"ProjectionExpression":"g[0]"}`, nestedIndex + "g"},
		{
			"query before the filter key check", opQuery,
			`{"TableName":"hrt","KeyConditionExpression":"pk = :a","FilterExpression":"sk.c = :a",` +
				`"ExpressionAttributeValues":{":a":{"S":"a"}}}`, nestedTable + "sk",
		},
		{
			"put before the condition", opPut,
			`{"TableName":"hrt","Item":{"pk":{"S":"a"},"sk":{"S":"b"}},"ConditionExpression":"g[1].a <= :v",` +
				`"ExpressionAttributeValues":{":v":{"N":"1"}}}`, nestedIndex + "g",
		},
		{
			"delete before the condition", opDeleteI,
			`{"TableName":"hrt",` + key + `,"ConditionExpression":"attribute_not_exists(pk.q)"}`, nestedTable + "pk",
		},
		{
			"update before applying", opUpdateItem,
			`{"TableName":"hrt",` + key + `,"UpdateExpression":"SET q = sk.z"}`, nestedTable + "sk",
		},
		{
			"batch get projection", opBatchGet,
			`{"RequestItems":{"hrt":{"Keys":[{"pk":{"S":"a"},"sk":{"S":"b"}}],"ProjectionExpression":"n[0]"}}}`,
			nestedIndex + "n",
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			s.fails(t, row.op, row.body, "ValidationException", row.message)
		})
	}

	// A path below a non-key attribute, or a key attribute named whole, passes.
	s.ok(t, opScan, `{"TableName":"hrt","FilterExpression":"attribute_exists(m.x) AND sk = pk"}`)
	s.ok(t, opUpdateItem, `{"TableName":"hrt",`+key+`,"UpdateExpression":"SET m = :m",`+
		`"ExpressionAttributeValues":{":m":{"M":{"x":{"S":"y"}}}}}`)
}
