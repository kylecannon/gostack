package logs_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	logsapi "github.com/kylecannon/gostack/internal/api/logs"
	"github.com/kylecannon/gostack/internal/persist"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/stretchr/testify/require"
)

// fillEveryKind runs every operation that changes state, so the state holds a
// group of each kind: retention set and removed, tagged by name and by ARN,
// events stored out of order across two streams, a deleted stream and a
// deleted group.
func fillEveryKind(c *client) {
	arn := "arn:aws:logs:us-east-1:000000000000:log-group:" + groupA
	base := now() - 60_000

	c.ok("CreateLogGroup", obj{kLogGroupName: groupA, kTags: obj{"a": "1"}, "kmsKeyId": "alias/k"})
	c.ok("CreateLogStream", obj{kLogGroupName: groupA, kLogStreamName: streamA})
	c.ok("CreateLogStream", obj{kLogGroupName: groupA, kLogStreamName: streamB})
	c.ok("CreateLogStream", obj{kLogGroupName: groupA, kLogStreamName: "gone"})
	c.ok("DeleteLogStream", obj{kLogGroupName: groupA, kLogStreamName: "gone"})
	c.put(groupA, streamA, base+10, nameA10, base+30, "a-30")
	c.put(groupA, streamA, base, "a-0", base+20, nameA20)
	c.put(groupA, streamB, base+5, "b-5 \xff not utf-8")
	c.ok("PutRetentionPolicy", obj{kLogGroupName: groupA, kRetentionInDays: 30})
	c.ok("TagLogGroup", obj{kLogGroupName: groupA, kTags: obj{"b": "2"}})
	c.ok("TagResource", obj{kResourceArn: arn, kTags: obj{"c": "3", "d": "4"}})
	c.ok("UntagLogGroup", obj{kLogGroupName: groupA, kTags: []string{"b"}})
	c.ok("UntagResource", obj{kResourceArn: arn, "tagKeys": []string{"d"}})

	c.ok("CreateLogGroup", obj{kLogGroupName: sfnGroup, "logGroupClass": "INFREQUENT_ACCESS"})
	c.ok("PutRetentionPolicy", obj{kLogGroupName: sfnGroup, kRetentionInDays: 1})
	c.ok("DeleteRetentionPolicy", obj{kLogGroupName: sfnGroup})

	c.ok("CreateLogGroup", obj{kLogGroupName: "deleted"})
	c.ok("DeleteLogGroup", obj{kLogGroupName: "deleted"})

	c.region = euWest1
	c.group("other-region", "s")
	c.put("other-region", "s", base, "eu")
	c.region = ""
}

// reads is every read of the state fillEveryKind leaves, in each region, and
// of a put at the time at after them.
func reads(c *client, at float64) []map[string]any {
	var out []map[string]any

	for _, region := range []string{"", euWest1} {
		c.region = region
		out = append(out, c.ok("DescribeLogGroups", obj{}))
	}

	c.region = ""
	out = append(out,
		c.ok("DescribeLogStreams", obj{kLogGroupName: groupA}),
		c.ok("GetLogEvents", obj{kLogGroupName: groupA, kLogStreamName: streamA, kStartFromHead: true}),
		c.ok("FilterLogEvents", obj{kLogGroupName: groupA}),
		c.ok("ListTagsLogGroup", obj{kLogGroupName: groupA}),
	)

	// The next put continues the group's eventIds and the stream's sequence.
	// Its ingestion time is the clock's, so it is left out.
	out = append(out, c.put(groupA, streamA, at, "after"))

	after := c.ok("FilterLogEvents", obj{kLogGroupName: groupA, kStartTime: at})
	for _, e := range list(c.t, after, "events") {
		delete(e, "ingestionTime")
	}

	return append(out, after)
}

// TestPersistedLogsSurviveARestart writes every kind of state through the
// gateway, flushes it in each PERSIST_FORMAT, loads it into a new provider and
// checks every read answers as before the restart.
func TestPersistedLogsSurviveARestart(t *testing.T) {
	for format, file := range map[persist.Format]string{
		persist.FormatJSON: "store.json", persist.FormatBinary: "store.bin",
	} {
		t.Run(string(format), func(t *testing.T) {
			dir := t.TempDir()
			eng, c := startEngine(t, dir, format)

			fillEveryKind(c)
			require.NoError(t, eng.Flush(t.Context()))

			_, err := os.Stat(filepath.Join(dir, logsName, file))
			require.NoError(t, err)

			at := now()
			want := reads(c, at)

			_, loaded := startEngine(t, dir, format)
			require.Equal(t, want, reads(loaded, at))

			entries, err := os.ReadDir(filepath.Join(dir, logsName))
			require.NoError(t, err)

			for _, e := range entries {
				require.NotContains(t, e.Name(), "unloadable", "the engine moved the snapshot aside")
			}
		})
	}
}

// TestEveryMutatingOperationMarksDirty checks the persistence rule covers the
// operations that change state and nothing else the provider implements.
func TestEveryMutatingOperationMarksDirty(t *testing.T) {
	reg := logs.New().Registration()

	implemented, ok := service.Implemented(reg.Handler, logsapi.Operations, logsapi.OperationMethod)
	require.True(t, ok)

	reads := map[string]bool{
		"DescribeLogGroups": true, "DescribeLogStreams": true, "FilterLogEvents": true, "GetLogEvents": true,
		"ListLogGroups": true, "ListTagsForResource": true, "ListTagsLogGroup": true,
	}

	for _, operation := range implemented {
		require.Equal(t, !reads[operation], reg.Mutating(operation), operation)
	}

	require.False(t, reg.Mutating("PutMetricFilter"), "a 501 changes nothing")
}

// TestRestoreRefusesABrokenSnapshot leaves Logs empty for a snapshot it
// cannot trust.
func TestRestoreRefusesABrokenSnapshot(t *testing.T) {
	// state is one state of account a and region r holding groups.
	state := func(groups string) string { return `{"account":"a","region":"r","groups":[` + groups + `]}` }
	// snapshot is a version 1 snapshot of states.
	snapshot := func(states ...string) string {
		return `{"v":1,"data":{"states":[` + strings.Join(states, ",") + `]}}`
	}

	for name, raw := range map[string]string{
		"version": `{"v":2,"data":{"states":[]}}`,
		"twice":   snapshot(state(""), state("")),
		"seq past next": snapshot(state(
			`{"name":"g","nextSeq":1,"streams":[{"name":"s","events":[{"t":1,"s":1,"m":"x"}]}]}`)),
		"out of order": snapshot(state(
			`{"name":"g","nextSeq":9,"streams":[{"name":"s","events":[{"t":2,"s":1,"m":"x"},{"t":1,"s":2,"m":"y"}]}]}`)),
		"seq twice": snapshot(state(`{"name":"g","nextSeq":9,"streams":[` +
			`{"name":"s","events":[{"t":1,"s":1,"m":"x"}]},{"name":"t","events":[{"t":1,"s":1,"m":"y"}]}]}`)),
		"no group name": snapshot(state(`{"name":"","streams":[]}`)),
		"not json":      `{`,
	} {
		t.Run(name, func(t *testing.T) {
			p := logs.New()
			c := newClient(t, p)
			c.ok("CreateLogGroup", obj{kLogGroupName: groupA})

			require.Error(t, p.Restore(bytes.NewReader([]byte(raw))))
			require.Empty(t, list(t, c.ok("DescribeLogGroups", obj{}), "logGroups"))
		})
	}
}

// FuzzRestore holds that no snapshot panics Restore, and that a snapshot it
// accepts writes back to the same bytes after a second Restore.
func FuzzRestore(f *testing.F) {
	f.Add([]byte(`{"v":1,"data":{"states":[{"account":"000000000000","region":"us-east-1","groups":[` +
		`{"name":"g","created":1,"retention":7,"class":"STANDARD","tags":{"a":"b"},"nextSeq":3,"streams":[` +
		`{"name":"s","created":1,"uploads":2,"lastIngestion":5,"events":` +
		`[{"t":1,"i":5,"s":0,"m":"x"},{"t":1,"i":5,"s":2,"m":"y"}]}]}]}]}}`))
	f.Add([]byte(`{"v":1,"data":{"states":[]}}`))

	f.Fuzz(func(t *testing.T, raw []byte) {
		p := logs.New()
		if p.Restore(bytes.NewReader(raw)) != nil {
			return
		}

		var first bytes.Buffer
		require.NoError(t, p.Snapshot(&first))

		again := logs.New()
		require.NoError(t, again.Restore(bytes.NewReader(first.Bytes())))

		var second bytes.Buffer
		require.NoError(t, again.Snapshot(&second))
		require.Equal(t, first.String(), second.String())
	})
}
