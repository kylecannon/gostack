---
paths:
  - "internal/service/dynamodb/**"
  - "internal/service/dynamodbstreams/**"
verified-at: 22646f1be4d87af879a5c4d327ad68e7cdcd66c9
---
# DynamoDB and Streams
The DynamoDB table and item engine: expressions, PartiQL, transactions, TTL and per-table streams. `dynamodbstreams` is a stateless read layer over the engine's stream shards.
- Entry points: `dynamodb/provider.go`, `dynamodb/state.go`, `dynamodb/table/table.go`, `dynamodb/value/doc.go`, `dynamodb/streams.go`, `dynamodb/snapshot.go`, `dynamodbstreams/provider.go`.
- How it works:
  - **Storage:** items are immutable `Packed` strings (`value/pack.go`), and a write replaces the whole item. Secondary indexes are kept per table in `table.go`. `value/doc.go` sets the lifetime rules for the Item, View, Peek and ViewSelect decoders.
  - **Expressions:** `expression/` handles parse, condition, update, key condition and projection. The legacy forms are in `legacy*.go`.
  - **PartiQL:** parser in `partiql/`, planner and writes in `partiql*.go`.
  - **Transactions:** `transact-write.go` and `transact-get.go` take locks in table-id order.
  - **TTL** (`ttl.go`): expired items go only through the developer DELETE endpoint, or an hourly sweep with `DYNAMODB_REMOVE_EXPIRED_ITEMS`.
  - **Streams:** a table `Observer` (`streams.go`) records changes under the table write lock into `stream/log.go`. It keeps one shard per table, 24 hours of records and at most 256 MiB.
  - **Snapshot:** one cut of every table with all table locks held, encoded after they are released. `snapshot-streams.go` saves stream records under the `dynamodbstreams` name.
- Touches: keys-and-config (`dynamodb/kms.go` calls KMS); state (Snapshotter); the generated `internal/api/{dynamodb,dynamodbstreams}`; `internal/protocol/awsjson`.
- Watch out:
  - `Change.New` can share bytes with the old item, so an observer must keep the packed strings. A PutItem packed from the request's json (`WritePackedKeys`) has only key attributes in `New` (`NewKeys`).
  - A `Peek` string is overwritten by the next `Peek`.
  - Secondary indexes and ClientRequestTokens are not persisted. Indexes are rebuilt on Restore.
  - Putting an unchanged item emits no stream record.
  - `dynamodbstreams` reads DynamoDB state directly, not through inproc. It has no reset of its own and never marks state changed.
  - Error messages copy DynamoDB Local's wording.
