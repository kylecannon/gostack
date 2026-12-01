//nolint:unqueryvet // the statements under test are PartiQL, SELECT * included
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
		// SQ-248 r7: a SELECT checks its WHERE, then its projection, against
		// the table's key and then each index's.
		{
			"select projection hash key", opStatement,
			`{"Statement":"SELECT pk[0], m.x FROM hrt WHERE pk = 'a'"}`, nestedTable + "pk",
		},
		{"select projection index key", opStatement, `{"Statement":"SELECT g.y, sk FROM hrt"}`, nestedIndex + "g"},
		{
			"select where before projection", opStatement,
			`{"Statement":"SELECT sk[1] FROM hrt WHERE pk = 'a' AND n.x = 1"}`, nestedIndex + "n",
		},
	}

	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()

			s.fails(t, row.op, row.body, "ValidationException", row.message)
		})
	}

	// SQ-248 r7/r8: a SELECT's filter (all of a Scan's WHERE, what a Query
	// leaves after its key condition) whose first value on a key attribute of
	// the table, or of the index the SELECT reads, from the last operator on
	// it, is of another type is refused (DataPlaneFunction.getKeyAttributes).
	// hrt keys pk and sk as S; lkk adds n (N), gkk adds g (S) and n.
	for _, stmt := range []string{
		`SELECT * FROM hrt WHERE pk = 'a' OR sk IN [1, 'x']`,
		`SELECT * FROM hrt WHERE pk = 'a' AND contains(pk, 1)`,
		`SELECT * FROM hrt WHERE pk = 'a' AND m = 1 AND sk IS NOT NULL`,
		`SELECT * FROM \"hrt\".\"lkk\" WHERE pk = 'a' AND m = 1 AND attribute_type(n, 'N')`,
		`SELECT * FROM \"hrt\".\"gkk\" WHERE m = 1 AND g IN [{'x': 1}, 'y']`,
	} {
		s.fails(t, opStatement, `{"Statement":"`+stmt+`"}`, "ValidationException",
			"One or more parameter values were invalid: Condition parameter type does not match schema type")
	}

	// Only the first value counts, a later operator on a name replaces an
	// earlier one, a key condition is not the filter's, an operator with no
	// value is passed over, and an index key is checked only when the SELECT
	// reads that index (r8: the image answers these on the table).
	for _, stmt := range []string{
		`SELECT * FROM hrt WHERE pk = 'a' AND sk IN ['x', 1]`,
		`SELECT * FROM \"hrt\".\"lkk\" WHERE pk = 'a' AND m = 1 AND n = 'x' AND n = 2`,
		`SELECT * FROM hrt WHERE pk = 'a' AND sk = 'b'`,
		`SELECT * FROM hrt WHERE pk = 'a' AND m = 1 AND n IS MISSING`,
		`SELECT * FROM hrt WHERE pk = 'a' AND size(n) > 'x'`,
		`SELECT * FROM hrt WHERE pk = 'a' AND m = 1 AND attribute_type(n, 'N')`,
		`SELECT * FROM hrt WHERE pk = 'a' AND sk = 'b' AND g IN [{'x': 1}, 'y']`,
		`SELECT * FROM \"hrt\".\"lkk\" WHERE pk = 'a' AND g IN [{'x': 1}, 'y']`,
	} {
		s.ok(t, opStatement, `{"Statement":"`+stmt+`"}`)
	}

	// The nested key check comes first.
	s.fails(t, opStatement, `{"Statement":"SELECT * FROM hrt WHERE pk = 'a' OR sk IN [1] OR g.x = 1"}`,
		"ValidationException", nestedIndex+"g")

	// A path below a non-key attribute, or a key attribute named whole, passes.
	s.ok(t, opScan, `{"TableName":"hrt","FilterExpression":"attribute_exists(m.x) AND sk = pk"}`)
	s.ok(t, opUpdateItem, `{"TableName":"hrt",`+key+`,"UpdateExpression":"SET m = :m",`+
		`"ExpressionAttributeValues":{":m":{"M":{"x":{"S":"y"}}}}}`)
}
