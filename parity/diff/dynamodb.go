//nolint:goconst,ireturn,mnd // fixture data; values are the SDK's AttributeValue union
package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const (
	// serviceDynamoDB is the service name the corpus, the rules and the known file use.
	serviceDynamoDB = "dynamodb"
	// genTable is the fixed table the generated cases read.
	genTable = "gen"
	// scratchTable is where the generated update and PartiQL cases write, each
	// to an item keyed by its own seed.
	scratchTable = "gen-scratch"
	// warmTimeout bounds the first call on a side: LocalStack starts DynamoDB
	// Local on it.
	warmTimeout = 2 * time.Minute
)

// item is a DynamoDB item.
type item = map[string]types.AttributeValue

func str(v string) types.AttributeValue       { return &types.AttributeValueMemberS{Value: v} }
func num(v string) types.AttributeValue       { return &types.AttributeValueMemberN{Value: v} }
func bin(v []byte) types.AttributeValue       { return &types.AttributeValueMemberB{Value: v} }
func boolv(v bool) types.AttributeValue       { return &types.AttributeValueMemberBOOL{Value: v} }
func null() types.AttributeValue              { return &types.AttributeValueMemberNULL{Value: true} }
func strSet(v ...string) types.AttributeValue { return &types.AttributeValueMemberSS{Value: v} }
func numSet(v ...string) types.AttributeValue { return &types.AttributeValueMemberNS{Value: v} }

func binSet(v ...[]byte) types.AttributeValue { return &types.AttributeValueMemberBS{Value: v} }

func list(v ...types.AttributeValue) types.AttributeValue {
	return &types.AttributeValueMemberL{Value: v}
}

func doc(v item) types.AttributeValue { return &types.AttributeValueMemberM{Value: v} }

// dynamodbCorpus is DynamoDB's corpus: the hand-written cases, then the
// generated ones over the fixed tables that first builds and last removes.
func dynamodbCorpus(opts corpusOptions) *corpus {
	c := &corpus{service: serviceDynamoDB, warm: warmDynamoDB}
	c.cases = append(c.cases, handWritten()...)

	if opts.generated > 0 || opts.seed != 0 {
		c.first = []*Case{{Name: "dynamodb/gen/fixture", Body: buildFixture}}
		c.last = []*Case{{Name: "dynamodb/gen/fixture-teardown", Body: removeFixture}}

		for _, g := range generators {
			for _, seed := range opts.seeds() {
				c.cases = append(c.cases, g.build(seed))
			}
		}
	}

	return c
}

// warmDynamoDB waits until both sides answer ListTables. Nothing is recorded.
func warmDynamoDB(ctx context.Context, a, b *side) error {
	for _, sd := range []*side{a, b} {
		deadline := time.Now().Add(warmTimeout)

		for {
			_, err := sd.ddb.ListTables(ctx, &dynamodb.ListTablesInput{})
			if err == nil {
				break
			}

			if time.Now().After(deadline) || ctx.Err() != nil {
				return fmt.Errorf("side %s never answered ListTables: %w", sd.label, err)
			}

			select {
			case <-ctx.Done():
			case <-time.After(pollInterval):
			}
		}
	}

	return nil
}

// tableName derives a case's table name from the case name, so each
// concurrent case has its own table and both sides use the same name.
func tableName(caseName string) string {
	name := strings.TrimPrefix(caseName, "dynamodb/")

	return "d-" + strings.NewReplacer("/", "-", "=", "-", " ", "-").Replace(name)
}

// keySchema builds a key schema and its attribute definitions from
// "name:type" pairs, hash first.
func keySchema(keys ...string) ([]types.KeySchemaElement, []types.AttributeDefinition) {
	schema := make([]types.KeySchemaElement, 0, len(keys))
	defs := make([]types.AttributeDefinition, 0, len(keys))

	for i, k := range keys {
		name, typ, _ := strings.Cut(k, ":")

		kind := types.KeyTypeHash
		if i > 0 {
			kind = types.KeyTypeRange
		}

		schema = append(schema, types.KeySchemaElement{AttributeName: aws.String(name), KeyType: kind})
		defs = append(defs, types.AttributeDefinition{
			AttributeName: aws.String(name), AttributeType: types.ScalarAttributeType(typ),
		})
	}

	return schema, defs
}

// tableInput is an on-demand CreateTable with the given "name:type" keys.
func tableInput(name string, keys ...string) *dynamodb.CreateTableInput {
	schema, defs := keySchema(keys...)

	return &dynamodb.CreateTableInput{
		TableName:            aws.String(name),
		KeySchema:            schema,
		AttributeDefinitions: defs,
		BillingMode:          types.BillingModePayPerRequest,
	}
}

// withGSI adds a global secondary index on the given "name:type" keys.
func withGSI(in *dynamodb.CreateTableInput, index string, proj types.Projection, keys ...string) {
	schema, defs := keySchema(keys...)
	in.GlobalSecondaryIndexes = append(in.GlobalSecondaryIndexes, types.GlobalSecondaryIndex{
		IndexName: aws.String(index), KeySchema: schema, Projection: &proj,
	})
	in.AttributeDefinitions = mergeDefs(in.AttributeDefinitions, defs)
}

// withLSI adds a local secondary index on the table's hash key and range.
func withLSI(in *dynamodb.CreateTableInput, index string, proj types.Projection, rng string) {
	hash := aws.ToString(in.KeySchema[0].AttributeName)
	schema, defs := keySchema(hash+":S", rng)
	in.LocalSecondaryIndexes = append(in.LocalSecondaryIndexes, types.LocalSecondaryIndex{
		IndexName: aws.String(index), KeySchema: schema, Projection: &proj,
	})
	in.AttributeDefinitions = mergeDefs(in.AttributeDefinitions, defs[1:])
}

func mergeDefs(have, add []types.AttributeDefinition) []types.AttributeDefinition {
	for _, d := range add {
		dup := false

		for _, h := range have {
			if aws.ToString(h.AttributeName) == aws.ToString(d.AttributeName) {
				dup = true
			}
		}

		if !dup {
			have = append(have, d)
		}
	}

	return have
}

func createTable(ctx context.Context, s *Session, in *dynamodb.CreateTableInput) {
	_, _ = call(ctx, s, "CreateTable", in, s.side.ddb.CreateTable)
}

func deleteTable(ctx context.Context, s *Session, name string) {
	_, _ = call(ctx, s, "DeleteTable", &dynamodb.DeleteTableInput{TableName: aws.String(name)}, s.side.ddb.DeleteTable)
}

func putItem(ctx context.Context, s *Session, table string, it item) {
	_, _ = call(ctx, s, "PutItem", &dynamodb.PutItemInput{TableName: aws.String(table), Item: it}, s.side.ddb.PutItem)
}

// projAll, projKeys and projInclude are the three index projections.
func projAll() types.Projection { return types.Projection{ProjectionType: types.ProjectionTypeAll} }

func projKeys() types.Projection {
	return types.Projection{ProjectionType: types.ProjectionTypeKeysOnly}
}

func projInclude(attrs ...string) types.Projection {
	return types.Projection{ProjectionType: types.ProjectionTypeInclude, NonKeyAttributes: attrs}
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
				"nums":  numSet("1", strconv.Itoa(i)),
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

// buildFixture creates the generated cases' tables and fills the read table.
func buildFixture(ctx context.Context, s *Session) {
	in := tableInput(genTable, "pk:S", "sk:N")
	withGSI(in, "byColor", projAll(), "color:S", "size:N")
	withLSI(in, "byName", projKeys(), "name:S")
	createTable(ctx, s, in)
	createTable(ctx, s, tableInput(scratchTable, "pk:S", "sk:N"))

	for _, it := range genItems() {
		putItem(ctx, s, genTable, it)
	}
}

func removeFixture(ctx context.Context, s *Session) {
	deleteTable(ctx, s, genTable)
	deleteTable(ctx, s, scratchTable)
}
