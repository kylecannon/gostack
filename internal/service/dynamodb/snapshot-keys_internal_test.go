package dynamodb

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/kylecannon/gostack/internal/persist/persisttest"
)

// tablesFile is the shape of a DynamoDB snapshot, which writeSnapshot writes by
// hand around the types it encodes through json: the accounts, then each
// account and region's tables, each its meta, its stream shard and its items.
type tablesFile struct {
	Version  int           `json:"v"`
	Accounts []accountData `json:"accounts"`
	States   []keysState   `json:"states"`
}

// keysState is one account and region's tables in a snapshot.
type keysState struct {
	Account string      `json:"account"`
	Region  string      `json:"region"`
	Tables  []keysTable `json:"tables"`
}

// keysTable is one table in a snapshot.
type keysTable struct {
	Meta  tableMeta        `json:"meta"`
	Shard *shardData       `json:"shard"`
	Items []jsontext.Value `json:"items"`
}

// Test_snapshotV1_holdsEveryKey fails when a v1 fixture holds no member for a
// field of the snapshot types, so the frozen fixtures cover every field and a
// renamed one fails their restore tests. The tables of the streams fixture
// cover what the main one has no stream for.
func Test_snapshotV1_holdsEveryKey(t *testing.T) {
	persisttest.RequireEveryKey[tablesFile](t, "testdata/snapshot-v1.json")
	persisttest.RequireEveryKey[streamsFile](t, "testdata/snapshot-v1-streams.streams.json")
}
