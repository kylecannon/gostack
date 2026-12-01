package main

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/kylecannon/gostack/internal/service"
	gostackddb "github.com/kylecannon/gostack/internal/service/dynamodb"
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

var _ = register(&harnessService{
	name:   serviceDynamoDB,
	corpus: dynamodbCorpus,
	rules:  dynamodbRules,
	warm:   warmDynamoDB,
	client: func(cfg aws.Config) any { return dynamodb.NewFromConfig(cfg) },
	gostack: func() gostackServices {
		return gostackServices{regs: []service.Registration{
			gostackddb.New(func() gostackddb.Settings { return gostackddb.Settings{} }, func(string) {}).Registration(),
		}}
	},
})

// ddb is the side's DynamoDB client.
func (sd *side) ddb() *dynamodb.Client {
	c, _ := sd.clients[serviceDynamoDB].(*dynamodb.Client)

	return c
}

// dynamodbCorpus is DynamoDB's corpus: the hand-written cases, then the
// generated ones over the fixed tables that first builds and last removes.
func dynamodbCorpus(opts corpusOptions) *corpus {
	c := &corpus{service: serviceDynamoDB}
	c.cases = append(c.cases, handWritten()...)

	if opts.generated > 0 || opts.seed != 0 {
		c.first = []*Case{{Name: "dynamodb/gen/fixture", Setup: buildFixture}}
		c.last = []*Case{{Name: "dynamodb/gen/fixture-teardown", Teardown: removeFixture}}

		for _, g := range dynamodbGenerators {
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
			_, err := sd.ddb().ListTables(ctx, &dynamodb.ListTablesInput{})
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
	_, _ = call(ctx, s, "CreateTable", in, s.side.ddb().CreateTable)
}

func deleteTable(ctx context.Context, s *Session, name string) {
	_, _ = call(ctx, s, "DeleteTable", &dynamodb.DeleteTableInput{TableName: aws.String(name)}, s.side.ddb().DeleteTable)
}

func putItem(ctx context.Context, s *Session, table string, it item) {
	_, _ = call(ctx, s, "PutItem", &dynamodb.PutItemInput{TableName: aws.String(table), Item: it}, s.side.ddb().PutItem)
}

// projAll, projKeys and projInclude are the three index projections.
func projAll() types.Projection { return types.Projection{ProjectionType: types.ProjectionTypeAll} }

func projKeys() types.Projection {
	return types.Projection{ProjectionType: types.ProjectionTypeKeysOnly}
}

func projInclude(attrs ...string) types.Projection {
	return types.Projection{ProjectionType: types.ProjectionTypeInclude, NonKeyAttributes: attrs}
}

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

		out, err := call(ctx, s, "Query", in, s.side.ddb().Query)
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

		out, err := call(ctx, s, "Scan", in, s.side.ddb().Scan)
		if err != nil || len(out.LastEvaluatedKey) == 0 {
			return
		}

		start = out.LastEvaluatedKey
	}
}

func values(kv ...any) map[string]types.AttributeValue { return withAttrs(nil, kv...) }

// dynamodbRules is DynamoDB's normalization (normalize.go).
var dynamodbRules = &serviceRules{
	fields: []rule{
		{
			paths: []string{"Table.TableId", "TableDescription.TableId"}, apply: replace,
			why: "a random UUID chosen at CreateTable",
		},
		{
			paths: []string{"Table.**.*DateTime", "TableDescription.**.*DateTime"}, apply: replace,
			why: "the clock at the call, which a wire body carries as a number",
		},
		{
			paths: []string{"Table.LatestStreamLabel", "TableDescription.LatestStreamLabel"}, apply: replace,
			why: "the stream's creation time",
		},
		{
			paths: []string{"Table.LatestStreamArn", "TableDescription.LatestStreamArn"}, apply: streamLabel,
			why: "ends with the stream label, the stream's creation time; the rest of the ARN is checked",
		},
		{
			ops: []string{"ExecuteStatement", "ListTagsOfResource"}, paths: []string{memberNextToken}, apply: replace,
			why: "an opaque continuation token; each server encodes its own",
		},
		{
			ops: []string{"BatchGetItem"}, paths: []string{"Responses.*"}, apply: sortList,
			why: "BatchGetItem documents no order for the items it returns. " +
				"Query, Scan and ExecuteStatement order is compared: sorting cannot fix which items a page holds",
		},
	},
	sets: "DynamoDB documents a set as unordered, and each server keeps its own order",
	headers: []header{
		{name: "Content-Type", why: "compared"},
		{name: "X-Amzn-Requestid", normalize: true, why: "a random id per request"},
		{
			name: "X-Amz-Crc32", normalize: true,
			why: "the CRC32 of the body, which carries normalized values, so it cannot match across servers",
		},
	},
}
