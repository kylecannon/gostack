package stepfunctions_test

import (
	"bytes"
	"fmt"
	"strconv"
	"sync"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// TestConcurrentChanges runs creates, updates, publishes, aliases, tags and
// deletes of separate machines and of one shared machine at once, with
// snapshots and lists beside them. Every operation holds the State's one lock
// for its whole run; CreateStateMachine releases it while it checks the log
// group and takes it again. Run it under -race with -count.
//
// Each shared create must answer with the one machine, and the shared
// machine's versions must be numbered 1..n with no number used twice.
func TestConcurrentChanges(t *testing.T) {
	const (
		writers = 8
		rounds  = 10
	)

	p := stepfunctions.New()
	c := newClient(t, p)

	var wg sync.WaitGroup

	shared := make([]any, writers)

	for w := range writers {
		wg.Go(func() {
			shared[w] = c.create(nameShared, nil)[kStateMachineArn]

			own := c.createARN(fmt.Sprintf("own-%d", w), obj{kPublish: true})
			for r := range rounds {
				c.ok(opUpdate, obj{
					kStateMachineArn: arnPrefix + nameShared, kRoleArn: fmt.Sprintf("%s-%d-%d", role, w, r), kPublish: true,
				})
				c.ok(opTag, obj{kResourceArn: own, kTags: []obj{{kKey: "r", kValue: strconv.Itoa(r)}}})
				c.ok(opCreateAlias, obj{kName: fmt.Sprintf("a%d", r), kRoutingConfiguration: []obj{
					{kStateMachineVersionArn: own + ":1", kWeight: 100},
				}})
			}

			c.ok(opDelete, obj{kStateMachineArn: own})
		})
	}

	wg.Go(func() {
		for range rounds {
			var buf bytes.Buffer
			require.NoError(t, p.Snapshot(&buf))
			c.ok(opList, obj{})
			c.ok(opListVersions, obj{kStateMachineArn: arnPrefix + nameShared})
		}
	})

	wg.Wait()

	for _, arn := range shared {
		require.Equal(t, arnPrefix+nameShared, arn)
	}

	machines := list(t, c.ok(opList, obj{}), "stateMachines")
	require.Equal(t, []any{nameShared}, field(machines, kName))

	versions := field(list(t, c.ok(opListVersions, obj{kStateMachineArn: arnPrefix + nameShared}), "stateMachineVersions"),
		kStateMachineVersionArn)
	require.Len(t, versions, writers*rounds)

	seen := map[any]bool{}
	for _, v := range versions {
		require.False(t, seen[v], "version %v twice", v)
		seen[v] = true
	}

	for n := 1; n <= writers*rounds; n++ {
		require.True(t, seen[fmt.Sprintf("%sshared:%d", arnPrefix, n)], "version %d missing", n)
	}
}
