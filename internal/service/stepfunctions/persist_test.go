package stepfunctions_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/stepfunctions"
	"github.com/stretchr/testify/require"
)

// succeedOnly is a definition of one Succeed state.
const succeedOnly = `{"StartAt":"E","States":{"E":{"Type":"Succeed"}}}`

// fillEveryKind runs every operation that changes state, so the state holds
// each kind of thing: a machine with logging, tracing, encryption and tags, a
// revision with versions, a deleted version, aliases, a deleted alias and a
// deleted machine.
func fillEveryKind(c *client) {
	c.logs("CreateLogGroup", obj{kLogGroupName: logGroup})

	arn := str(c.t, c.create("full", obj{
		kPublish: true, kVersionDescription: "first",
		kTags: []obj{{kKey: "a", kValue: "1"}, {kKey: "b", kValue: "2"}},
		kLoggingConfiguration: obj{
			kLevel: levelError, kIncludeExecutionData: true, kDestinations: []obj{logDestination(logGroup)},
		},
		"tracingConfiguration":    obj{"enabled": true},
		"encryptionConfiguration": obj{"type": "AWS_OWNED_KEY"},
	})[kStateMachineArn])

	c.ok(opUpdate, obj{kStateMachineArn: arn, kRoleArn: role + "2", kPublish: true})
	c.ok(opUpdate, obj{kStateMachineArn: arn, kRoleArn: role + "3", kPublish: true})
	c.ok(opDeleteVersion, obj{kStateMachineVersionArn: arn + ":2"})
	c.ok(opUpdate, obj{kStateMachineArn: arn, kDefinition: succeedOnly})
	c.ok(opTag, obj{kResourceArn: arn, kTags: []obj{{kKey: "a", kValue: "3"}}})
	c.ok(opUntag, obj{kResourceArn: arn, kTagKeys: []string{"b"}})

	routes := []obj{
		{kStateMachineVersionArn: arn + ":1", kWeight: 30},
		{kStateMachineVersionArn: arn + ":3", kWeight: 70},
	}
	alias := c.ok(opCreateAlias, obj{kName: aliasLive, kDescription: "d", kRoutingConfiguration: routes})
	c.ok(opUpdateAlias, obj{kStateMachineAliasArn: alias[kStateMachineAliasArn], kDescription: "e"})
	only := []obj{{kStateMachineVersionArn: arn + ":1", kWeight: 100}}
	gone := c.ok(opCreateAlias, obj{kName: "gone", kRoutingConfiguration: only})
	c.ok(opCreateAlias, obj{kName: "gone", kRoutingConfiguration: only})
	c.ok(opDeleteAlias, obj{kStateMachineAliasArn: gone[kStateMachineAliasArn]})

	c.create("plain", obj{kType: express})
	c.ok(opDelete, obj{kStateMachineArn: c.create("deleted", obj{kPublish: true})[kStateMachineArn]})
}

// reads is every read of the state fillEveryKind leaves.
func reads(c *client) []map[string]any {
	arn := arnPrefix + "full"

	out := make([]map[string]any, 0, 10)
	out = append(out,
		c.ok(opList, obj{}),
		c.ok(opDescribe, obj{kStateMachineArn: arn}),
		c.ok(opDescribe, obj{kStateMachineArn: arn + ":1"}),
		c.ok(opDescribe, obj{kStateMachineArn: arn + ":3"}),
		c.ok(opDescribe, obj{kStateMachineArn: arnPrefix + "plain"}),
		c.ok(opListVersions, obj{kStateMachineArn: arn}),
		c.ok(opListAliases, obj{kStateMachineArn: arn}),
		c.ok(opDescribeAlias, obj{kStateMachineAliasArn: arn + ":live"}),
		c.ok(opListTags, obj{kResourceArn: arn}),
	)

	// The next version continues the numbering: 4, never a reused 2. Its
	// creation date is the clock's, so it is left out.
	next := c.ok(opPublish, obj{kStateMachineArn: arn})
	delete(next, "creationDate")

	return append(out, next)
}

// TestPersistedStateSurvivesARestart writes every kind of state through the
// gateway, flushes it in each PERSIST_FORMAT, loads it into a new provider and
// checks every read answers as before the restart.
func TestPersistedStateSurvivesARestart(t *testing.T) {
	for format, file := range map[persist.Format]string{
		persist.FormatJSON: "store.json", persist.FormatBinary: "store.bin",
	} {
		t.Run(string(format), func(t *testing.T) {
			dir := t.TempDir()
			eng, c := startEngine(t, dir, format)

			fillEveryKind(c)
			require.NoError(t, eng.Flush(t.Context()))

			_, err := os.Stat(filepath.Join(dir, sfnName, file))
			require.NoError(t, err)

			_, loaded := startEngine(t, dir, format)
			want := reads(c)
			got := reads(loaded)
			require.Equal(t, want, got)

			described := got[1]
			require.JSONEq(t, succeedOnly, str(t, described[kDefinition]))
			require.Equal(t, role+"3", described[kRoleArn])
			require.Equal(t, obj{
				kLevel: levelError, kIncludeExecutionData: true,
				kDestinations: []any{map[string]any{"cloudWatchLogsLogGroup": map[string]any{
					"logGroupArn": "arn:aws:logs:us-east-1:000000000000:log-group:sfn:*",
				}}},
			}, described[kLoggingConfiguration])
			require.Equal(t, arnPrefix+"full:4", got[len(got)-1][kStateMachineVersionArn])

			entries, err := os.ReadDir(filepath.Join(dir, sfnName))
			require.NoError(t, err)

			for _, e := range entries {
				require.NotContains(t, e.Name(), "unloadable", "the engine moved the snapshot aside")
			}
		})
	}
}

// TestSnapshotIsStable restores a snapshot and writes it back to the same
// bytes.
func TestSnapshotIsStable(t *testing.T) {
	p := stepfunctions.New(nil)
	fillEveryKind(newClient(t, p))

	var saved bytes.Buffer
	require.NoError(t, p.Snapshot(&saved))

	restored := stepfunctions.New(nil)
	require.NoError(t, restored.Restore(bytes.NewReader(saved.Bytes())))

	var again bytes.Buffer
	require.NoError(t, restored.Snapshot(&again))
	require.Equal(t, saved.String(), again.String())
}

// TestEveryMutatingOperationMarksDirty checks the persistence rule covers the
// operations that change state and nothing else the provider implements. The
// operations on executions and their map runs and the task callbacks change
// nothing persisted: a run does not outlive the process.
func TestEveryMutatingOperationMarksDirty(t *testing.T) {
	reg := stepfunctions.New(nil).Registration()

	implemented, ok := service.Implemented(reg.Handler, sfnapi.Operations, sfnapi.OperationMethod)
	require.True(t, ok)

	for _, operation := range implemented {
		read := strings.HasPrefix(operation, "Describe") || strings.HasPrefix(operation, "List") ||
			strings.HasPrefix(operation, "Get") || strings.HasSuffix(operation, "Execution") ||
			strings.HasPrefix(operation, "SendTask") || operation == opUpdateMapRun ||
			operation == "ValidateStateMachineDefinition" || operation == "TestState"
		require.Equal(t, !read, reg.Mutating(operation), operation)
	}

	require.False(t, reg.Mutating("RedriveExecution"), "a 501 changes nothing")
}

// TestRestoreRefusesABrokenSnapshot leaves Step Functions empty for a snapshot
// it cannot trust.
func TestRestoreRefusesABrokenSnapshot(t *testing.T) {
	const account, region = "000000000000", "us-east-1"

	machine := `{"name":"m","arn":"` + arnPrefix + `m","definition":"{}","roleArn":"r","type":"STANDARD",` +
		`"logging":{"level":"OFF","includeExecutionData":false},"lastVersion":1,"published":{"":"` + arnPrefix + `m:1"}}`
	version := `{"number":1,"arn":"` + arnPrefix + `m:1","machineArn":"` + arnPrefix + `m","name":"m",` +
		`"definition":"{}","roleArn":"r","type":"STANDARD","logging":{"level":"OFF","includeExecutionData":false}}`
	state := func(machines, versions, aliases string) string {
		return `{"account":"` + account + `","region":"` + region + `","machines":[` + machines + `],"versions":[` +
			versions + `],"aliases":[` + aliases + `]}`
	}
	snapshot := func(states ...string) string { return `{"v":1,"data":{"states":[` + strings.Join(states, ",") + `]}}` }

	// The whole snapshot is good: each case below breaks one thing of it.
	good := stepfunctions.New(nil)
	require.NoError(t, good.Restore(strings.NewReader(snapshot(state(machine, version, "")))))

	for name, raw := range map[string]string{
		"version":        `{"v":2,"data":{"states":[]}}`,
		"place twice":    snapshot(state("", "", ""), state("", "", "")),
		"machine twice":  snapshot(state(machine+","+machine, version, "")),
		"arn not name's": snapshot(state(strings.Replace(machine, `"name":"m"`, `"name":"n"`, 1), version, "")),
		"orphan version": snapshot(state("", version, "")),
		"version past":   snapshot(state(machine, strings.Replace(version, `"number":1`, `"number":2`, 1), "")),
		"published gone": snapshot(state(machine, "", "")),
		"not json":       `{`,
	} {
		t.Run(name, func(t *testing.T) {
			p := stepfunctions.New(nil)
			c := newClient(t, p)
			c.create("kept", nil)

			require.Error(t, p.Restore(strings.NewReader(raw)))
			require.Empty(t, list(t, c.ok(opList, obj{}), "stateMachines"))
		})
	}
}

// twoMachines is a snapshot of machines m1 and m2, each with version 1, and
// the aliases m1:live, routing to m2:1, and m1:good, routing to m1:1. An
// earlier build stored such a cross-machine alias.
var twoMachines = func() string {
	machine := func(name string) string {
		return `{"name":"` + name + `","arn":"` + arnPrefix + name + `","definition":"{}","roleArn":"r",` +
			`"type":"STANDARD","logging":{"level":"OFF","includeExecutionData":false},"lastVersion":1,` +
			`"published":{"":"` + arnPrefix + name + `:1"}}`
	}
	version := func(name string) string {
		return `{"number":1,"arn":"` + arnPrefix + name + `:1","machineArn":"` + arnPrefix + name + `","name":"` +
			name + `","definition":"{}","roleArn":"r","type":"STANDARD",` +
			`"logging":{"level":"OFF","includeExecutionData":false}}`
	}
	alias := func(name, target string) string {
		return `{"name":"` + name + `","arn":"` + arnPrefix + `m1:` + name + `","machineArn":"` + arnPrefix + `m1",` +
			`"routing":[{"versionArn":"` + arnPrefix + target + `:1","weight":100}]}`
	}

	return `{"v":1,"data":{"states":[{"account":"000000000000","region":"us-east-1",` +
		`"machines":[` + machine("m1") + `,` + machine("m2") + `],` +
		`"versions":[` + version("m1") + `,` + version("m2") + `],` +
		`"aliases":[` + alias("good", "m1") + `,` + alias(aliasLive, "m2") + `,{"arn":""},null]}]}}`
}()

// TestRestoreDropsABadAlias restores a snapshot whose aliases include one that
// routes to another machine's version, one with no ARN and a null: those are
// left out and everything else is restored.
func TestRestoreDropsABadAlias(t *testing.T) {
	p := stepfunctions.New(nil)
	require.NoError(t, p.Restore(strings.NewReader(twoMachines)))

	c := newClient(t, p)
	require.Equal(t, []any{"m1", "m2"}, field(list(t, c.ok(opList, obj{}), "stateMachines"), kName))
	c.ok(opDescribe, obj{kStateMachineArn: arnPrefix + "m2:1"})

	aliases := list(t, c.ok(opListAliases, obj{kStateMachineArn: arnPrefix + "m1"}), "stateMachineAliases")
	require.Equal(t, []any{arnPrefix + "m1:good"}, field(aliases, kStateMachineAliasArn))

	// m2 goes with its version; m1:good still routes where it did.
	c.ok(opDelete, obj{kStateMachineArn: arnPrefix + "m2"})

	var saved bytes.Buffer
	require.NoError(t, p.Snapshot(&saved))
	require.NoError(t, stepfunctions.New(nil).Restore(bytes.NewReader(saved.Bytes())))
}

// FuzzRestore holds that no snapshot panics Restore, and that a snapshot it
// accepts writes back to the same bytes after a second Restore. Its corpus is
// in testdata/fuzz/FuzzRestore.
func FuzzRestore(f *testing.F) {
	f.Add([]byte(`{"v":1,"data":{"states":[]}}`))
	f.Add([]byte(twoMachines))
	f.Add([]byte(`{"v":1,"data":{"states":[{"account":"000000000000","region":"us-east-1","machines":[` +
		`{"name":"m","arn":"arn:aws:states:us-east-1:000000000000:stateMachine:m","definition":"{}",` +
		`"roleArn":"r","type":"STANDARD","logging":{"level":"OFF","includeExecutionData":false},"lastVersion":1,` +
		`"published":{"":"arn:aws:states:us-east-1:000000000000:stateMachine:m:1"}}],"versions":[{"number":1,` +
		`"arn":"arn:aws:states:us-east-1:000000000000:stateMachine:m:1","machineArn":` +
		`"arn:aws:states:us-east-1:000000000000:stateMachine:m","name":"m","definition":"{}","roleArn":"r",` +
		`"type":"STANDARD","logging":{"level":"OFF","includeExecutionData":false}}],"aliases":[]}]}}`))

	f.Fuzz(func(t *testing.T, raw []byte) {
		p := stepfunctions.New(nil)
		if p.Restore(bytes.NewReader(raw)) != nil {
			return
		}

		var first bytes.Buffer
		require.NoError(t, p.Snapshot(&first))

		again := stepfunctions.New(nil)
		require.NoError(t, again.Restore(bytes.NewReader(first.Bytes())))

		var second bytes.Buffer
		require.NoError(t, again.Snapshot(&second))
		require.Equal(t, first.String(), second.String())
	})
}
