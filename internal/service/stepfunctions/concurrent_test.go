package stepfunctions_test

import (
	"bytes"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// TestConcurrentChanges runs creates, updates, publishes, aliases, tags and
// deletes of separate machines and of one shared machine at once, with
// snapshots and lists beside them. Every operation holds the State's one lock
// while it reads or writes; CreateStateMachine releases it while it checks the
// log group and the definition, and UpdateStateMachine while it checks the
// definition, and each takes it again. Run it under -race with -count.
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

	// The reader lists the shared machine's versions, so it starts once the
	// first create of that machine has answered.
	created := make(chan struct{})

	var once sync.Once

	for w := range writers {
		wg.Go(func() {
			// A writer that fails before its create answers still frees the reader.
			defer once.Do(func() { close(created) })

			shared[w] = c.create(nameShared, nil)[kStateMachineArn]

			once.Do(func() { close(created) })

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
		<-created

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

// TestConcurrentUpdateAndRecreate updates one machine to a definition only a
// STANDARD machine accepts while another goroutine deletes it and creates it
// again as STANDARD or EXPRESS. UpdateStateMachine checks the definition with
// no lock held, so an update can find an EXPRESS machine where it checked a
// STANDARD one: it must check again and refuse, never store the definition.
// Each update answers 200, StateMachineDoesNotExist or InvalidDefinition.
func TestConcurrentUpdateAndRecreate(t *testing.T) {
	const (
		updaters = 4
		rounds   = 40
		name     = "recreated"
		syncTask = `{"StartAt":"T","States":{"T":{"Type":"Task",` +
			`"Resource":"arn:aws:states:::states:startExecution.sync:2","End":true}}}`
	)

	c := newClient(t, stepfunctions.New())
	arn := c.createARN(name, nil)

	var wg sync.WaitGroup

	for range updaters {
		wg.Go(func() {
			for range rounds {
				status, out := c.call("AWSStepFunctions", opUpdate, obj{kStateMachineArn: arn, kDefinition: syncTask})
				if status != http.StatusOK {
					require.Contains(t, []any{"StateMachineDoesNotExist", "InvalidDefinition"}, out["__type"], "%v", out)
				}
			}
		})
	}

	wg.Go(func() {
		for r := range rounds {
			described := c.ok(opDescribe, obj{kStateMachineArn: arn})
			if described[kType] == express {
				require.NotEqual(t, syncTask, described[kDefinition], "an EXPRESS machine took a .sync task")
			}

			c.ok(opDelete, obj{kStateMachineArn: arn})

			kind := "STANDARD"
			if r%2 == 0 {
				kind = express
			}

			c.create(name, obj{kType: kind})
		}
	})

	wg.Wait()
}
