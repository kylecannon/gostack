package logs_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/stretchr/testify/require"
)

const (
	groupA   = "/aws/lambda/fn"
	streamA  = "2024/01/01/[$LATEST]abc"
	streamB  = "2024/01/01/[$LATEST]def"
	errParam = "InvalidParameterException"
	errFound = "ResourceNotFoundException"
	errExist = "ResourceAlreadyExistsException"
)

// TestEventsComeBackInOrder writes events to two streams, the second batch of
// one stream older than its first, and reads them back with GetLogEvents and
// FilterLogEvents: each in timestamp order with its timestamp, the filter
// interleaving the streams.
func TestEventsComeBackInOrder(t *testing.T) {
	c := newClient(t, logs.New())
	c.group(groupA, streamA)
	c.ok("CreateLogStream", obj{kLogGroupName: groupA, kLogStreamName: streamB})

	base := now() - 60_000
	c.put(groupA, streamA, base+10, nameA10, base+30, "a-30")
	c.put(groupA, streamA, base, "a-0", base+20, nameA20, base+30, "a-30b")
	c.put(groupA, streamB, base+5, "b-5", base+25, "b-25")

	want := []any{"a-0", nameA10, nameA20, "a-30", "a-30b"}

	for _, head := range []bool{true, false} {
		out := c.ok("GetLogEvents", obj{kLogGroupName: groupA, kLogStreamName: streamA, kStartFromHead: head})
		events := list(t, out, "events")
		require.Equal(t, want, field(events, kMessage))
		require.Equal(t, []any{base, base + 10, base + 20, base + 30, base + 30}, field(events, kTimestamp))

		for _, e := range events {
			require.NotNil(t, e["ingestionTime"])
		}
	}

	out := c.ok("FilterLogEvents", obj{kLogGroupName: groupA})
	events := list(t, out, "events")
	require.Equal(t, []any{"a-0", "b-5", nameA10, nameA20, "b-25", "a-30", "a-30b"}, field(events, kMessage))
	require.Equal(t, []any{streamA, streamB, streamA, streamA, streamB, streamA, streamA}, field(events, kLogStreamName))
	require.NotContains(t, out, kNextToken)

	ids := map[any]bool{}
	for _, e := range events {
		ids[e["eventId"]] = true
	}

	require.Len(t, ids, len(events), "every event has its own eventId")

	out = c.ok("FilterLogEvents", obj{
		kLogGroupName: groupA, kLogStreamNames: []string{streamB}, kStartTime: base + 5, "endTime": base + 25,
	})
	require.Equal(t, []any{"b-5", "b-25"}, field(list(t, out, "events"), kMessage), "both bounds are included")

	out = c.ok("GetLogEvents", obj{
		kLogGroupName: groupA, kLogStreamName: streamA, kStartTime: base + 10, "endTime": base + 30,
	})
	require.Equal(t, []any{nameA10, nameA20}, field(list(t, out, "events"), kMessage), "endTime is excluded")
}

// TestGetLogEventsPages reads a stream a page at a time, forward from the head
// and backward from the end, and checks the token of the last page repeats.
func TestGetLogEventsPages(t *testing.T) {
	c := newClient(t, logs.New())
	c.group(groupA, streamA)

	base := now() - 60_000

	batch := make([]any, 0, 10)
	for i := range 5 {
		batch = append(batch, base+float64(i), fmt.Sprintf("m%d", i))
	}

	c.put(groupA, streamA, batch...)

	read := func(body obj) ([]any, string, string) {
		t.Helper()

		out := c.ok("GetLogEvents", body)

		forward, okF := out["nextForwardToken"].(string)
		backward, okB := out["nextBackwardToken"].(string)
		require.True(t, okF && okB, "%v", out)

		return field(list(t, out, "events"), kMessage), forward, backward
	}

	req := obj{kLogGroupName: groupA, kLogStreamName: streamA, kLimit: 2, kStartFromHead: true}
	got, forward, _ := read(req)
	require.Equal(t, []any{"m0", "m1"}, got)

	req[kNextToken] = forward
	got, forward, _ = read(req)
	require.Equal(t, []any{"m2", "m3"}, got)

	req[kNextToken] = forward
	got, forward, _ = read(req)
	require.Equal(t, []any{"m4"}, got)

	req[kNextToken] = forward
	got, again, _ := read(req)
	require.Empty(t, got)
	require.Equal(t, forward, again, "the end answers the token it was given")

	req = obj{kLogGroupName: groupA, kLogStreamName: streamA, kLimit: 2}
	got, _, backward := read(req)
	require.Equal(t, []any{"m3", "m4"}, got)

	req[kNextToken] = backward
	got, _, backward = read(req)
	require.Equal(t, []any{"m1", "m2"}, got)

	req[kNextToken] = backward
	got, _, _ = read(req)
	require.Equal(t, []any{"m0"}, got)
}

// TestFilterLogEventsPages reads 25 events 20 at a time, as LocalStack's
// test_filter_log_events_pagination does, and filters them by a pattern.
func TestFilterLogEventsPages(t *testing.T) {
	c := newClient(t, logs.New())
	c.group(groupA, streamA)

	base := now() - 60_000

	batch := make([]any, 0, 50)
	for i := range 25 {
		batch = append(batch, base+float64(i*100), fmt.Sprintf("Message number %d", i))
	}

	c.put(groupA, streamA, batch...)

	out := c.ok("FilterLogEvents", obj{kLogGroupName: groupA, kLogStreamNames: []string{streamA}, kLimit: 20})
	first := list(t, out, "events")
	require.Len(t, first, 20)
	require.Contains(t, out, kNextToken)

	out = c.ok("FilterLogEvents", obj{
		kLogGroupName: groupA, kLogStreamNames: []string{streamA}, kLimit: 20, kNextToken: out[kNextToken],
	})
	second := list(t, out, "events")
	require.Len(t, second, 5)
	require.Equal(t, "Message number 20", second[0][kMessage])
	require.NotContains(t, out, kNextToken)

	// A stream named twice is read once, and searchedLogStreams is the empty
	// list the API reference has returned since 2020.
	out = c.ok("FilterLogEvents", obj{kLogGroupName: groupA, kLogStreamNames: []string{streamA, streamA}})
	require.Len(t, list(t, out, "events"), 25)
	require.Equal(t, []any{}, out["searchedLogStreams"])

	out = c.ok("FilterLogEvents", obj{"logGroupName": groupA, kFilterPattern: `"number 2" -21`})
	require.Equal(t, []any{
		"Message number 2", "Message number 20", "Message number 22", "Message number 23",
		"Message number 24",
	}, field(list(t, out, "events"), kMessage))
}

// TestPutLogEventsRejects checks what a put refuses whole and what it leaves
// out of the stream and reports.
func TestPutLogEventsRejects(t *testing.T) {
	c := newClient(t, logs.New())
	c.group(groupA, streamA)

	at := now()

	c.fail("PutLogEvents", obj{kLogGroupName: groupA, kLogStreamName: streamA, kLogEvents: []obj{
		{kTimestamp: at, kMessage: "b"}, {kTimestamp: at - 1, kMessage: "a"},
	}}, errParam, "Log events in a single PutLogEvents request must be in chronological order.")

	c.fail("PutLogEvents", obj{kLogGroupName: groupA, kLogStreamName: nameMiss, kLogEvents: []obj{
		{kTimestamp: at, kMessage: "a"},
	}}, errFound, "The specified log stream does not exist.")

	c.fail("PutLogEvents", obj{kLogGroupName: nameMiss, kLogStreamName: streamA, kLogEvents: []obj{
		{kTimestamp: at, kMessage: "a"},
	}}, errFound, "The specified log group does not exist.")

	day := float64(24 * 60 * 60 * 1000)
	c.fail("PutLogEvents", obj{kLogGroupName: groupA, kLogStreamName: streamA, kLogEvents: []obj{
		{kTimestamp: at - day - 1, kMessage: "a"}, {kTimestamp: at, kMessage: "b"},
	}}, errParam,
		"The batch of log events in a single PutLogEvents request cannot span more than 24 hours.")

	// tooOldLogEventEndIndex is exclusive, as the API reference defines it.
	out := c.put(groupA, streamA, at-15*day, "old", at-15*day+1, "old2")
	require.Equal(t, map[string]any{"tooOldLogEventEndIndex": float64(2)}, out["rejectedLogEventsInfo"])
	require.Len(t, out["nextSequenceToken"], 56)

	// Only the events neither too old nor too new count toward the 24 hours.
	out = c.put(groupA, streamA, at-30*day, "older", at-1, "first")
	require.Equal(t, map[string]any{"tooOldLogEventEndIndex": float64(1)}, out["rejectedLogEventsInfo"])

	hour := float64(60 * 60 * 1000)
	out = c.put(groupA, streamA, at, "kept", at+3*hour, "new", at+3*hour+1, "new2")
	require.Equal(t, map[string]any{"tooNewLogEventStartIndex": float64(1)}, out["rejectedLogEventsInfo"])

	got := c.ok("GetLogEvents", obj{kLogGroupName: groupA, kLogStreamName: streamA})
	require.Equal(t, []any{"first", "kept"}, field(list(t, got, "events"), kMessage))

	// Events before the retention period are left out, as the PutLogEvents
	// reference says, and expiredLogEventEndIndex is exclusive like
	// tooOldLogEventEndIndex.
	c.ok("PutRetentionPolicy", obj{kLogGroupName: groupA, kRetentionInDays: 1})
	out = c.put(groupA, streamA, at-2*day, "expired", at-2*day+1, "expired2")
	require.Equal(t, map[string]any{"expiredLogEventEndIndex": float64(2)}, out["rejectedLogEventsInfo"])

	got = c.ok("GetLogEvents", obj{kLogGroupName: groupA, kLogStreamName: streamA})
	require.Equal(t, []any{"first", "kept"}, field(list(t, got, "events"), kMessage))
}

// TestGroupsAndStreams checks the describe answers and the errors of the group
// and stream operations.
func TestGroupsAndStreams(t *testing.T) {
	c := newClient(t, logs.New())
	c.group(groupA, streamA)
	c.ok("CreateLogGroup", obj{kLogGroupName: sfnGroup})

	c.fail("CreateLogGroup", obj{kLogGroupName: groupA}, errExist,
		"The specified log group already exists")
	c.fail("CreateLogStream", obj{kLogGroupName: groupA, kLogStreamName: streamA}, errExist,
		"The specified log stream already exists")
	c.fail("CreateLogGroup", obj{kLogGroupName: strings.Repeat("g", 513)}, errParam,
		"Invalid LogGroup or LogStream, both must have length less than or equal to 512.")
	c.fail("CreateLogStream", obj{kLogGroupName: nameMiss, kLogStreamName: "s"}, errFound,
		"The specified log group does not exist.")
	c.fail("DescribeLogGroups", obj{kLogGroupNamePrefix: "/aws", kLogGroupNamePattern: "fn"},
		errParam, "LogGroup name prefix and LogGroup name pattern are mutually exclusive parameters.")
	c.fail("DescribeLogStreams", obj{kLogGroupName: groupA, kLogGroupIdentifier: groupA},
		"ValidationException", "LogGroup name and LogGroup ARN are mutually exclusive parameters.")
	c.fail("DescribeLogStreams", obj{kLogGroupName: groupA, "orderBy": "LastEventTime", kLogStreamNamePrefix: "x"},
		errParam, "Cannot order by LastEventTime with a logStreamNamePrefix.")
	c.fail("GetLogEvents", obj{kLogGroupName: groupA, kLogStreamName: streamA, kLimit: 10001},
		errParam, "1 validation error detected: Value '10001' at 'limit' failed to satisfy "+
			"constraint: Member must have value less than or equal to 10000")
	c.fail("FilterLogEvents", obj{kLogGroupName: groupA, kLimit: 10001}, errParam, "")

	// botocore bounds a filter pattern at 1,024; the parser recurses per
	// parenthesis, so the bound is what keeps a deep pattern from ending the
	// process.
	deep := "{" + strings.Repeat("(", 1022) + "}"
	c.ok("FilterLogEvents", obj{kLogGroupName: groupA, kFilterPattern: deep})
	c.fail("FilterLogEvents", obj{kLogGroupName: groupA, kFilterPattern: deep + " "}, errParam,
		"1 validation error detected: Value '"+deep+" ' at 'filterPattern' failed to satisfy "+
			"constraint: Member must have length less than or equal to 1024")
	c.fail("FilterLogEvents", obj{kLogGroupName: groupA, kFilterPattern: "{" + strings.Repeat("(", 2<<20) + "}"},
		errParam, "")
	c.fail("GetLogEvents", obj{kLogGroupName: groupA, kLogStreamName: streamA, kNextToken: "bogus"},
		errParam, "The specified nextToken is invalid.")
	c.fail("FilterLogEvents", obj{kLogGroupName: groupA, kNextToken: "bogus"},
		errParam, "The specified nextToken is invalid.")

	out := c.ok("DescribeLogGroups", obj{kLogGroupNamePrefix: "/aws/lambda"})
	groups := list(t, out, "logGroups")
	require.Len(t, groups, 1)

	arn := "arn:aws:logs:us-east-1:000000000000:log-group:" + groupA
	require.Equal(t, groupA, groups[0][kLogGroupName])
	require.Equal(t, arn+":*", groups[0]["arn"])
	require.Equal(t, arn, groups[0]["logGroupArn"])
	require.Equal(t, "STANDARD", groups[0]["logGroupClass"])
	require.InDelta(t, 0, groups[0]["storedBytes"], 0)
	require.InDelta(t, 0, groups[0]["metricFilterCount"], 0)
	require.NotContains(t, groups[0], kRetentionInDays)

	out = c.ok("DescribeLogGroups", obj{kLogGroupNamePattern: "states"})
	require.Equal(t, []any{sfnGroup}, field(list(t, out, "logGroups"), kLogGroupName),
		"a pattern is a substring")
	out = c.ok("DescribeLogGroups", obj{kLogGroupNamePattern: "STATES"})
	require.Empty(t, list(t, out, "logGroups"), "a pattern is case-sensitive")
	out = c.ok("ListLogGroups", obj{kLogGroupNamePattern: "STATES"})
	require.Empty(t, list(t, out, "logGroups"), "a pattern is case-sensitive")

	c.ok("PutRetentionPolicy", obj{kLogGroupName: groupA, kRetentionInDays: 7})
	c.fail("PutRetentionPolicy", obj{kLogGroupName: groupA, kRetentionInDays: 2}, errParam, "")

	out = c.ok("DescribeLogGroups", obj{kLogGroupNamePrefix: groupA})
	require.InDelta(t, 7, list(t, out, "logGroups")[0][kRetentionInDays], 0)

	c.ok("DeleteRetentionPolicy", obj{kLogGroupName: groupA})
	out = c.ok("DescribeLogGroups", obj{kLogGroupNamePrefix: groupA})
	require.NotContains(t, list(t, out, "logGroups")[0], kRetentionInDays)

	out = c.ok("DescribeLogStreams", obj{kLogGroupIdentifier: arn + ":*"})
	streams := list(t, out, "logStreams")
	require.Len(t, streams, 1)
	require.Equal(t, arn+":log-stream:"+streamA, streams[0]["arn"])
	require.NotContains(t, streams[0], "lastEventTimestamp", "a stream with no events has no event times")

	at := now()
	c.put(groupA, streamA, at, "hello")

	out = c.ok("DescribeLogStreams", obj{kLogGroupName: groupA})
	streams = list(t, out, "logStreams")
	require.InDelta(t, at, streams[0]["firstEventTimestamp"], 0)
	require.InDelta(t, at, streams[0]["lastEventTimestamp"], 0)
	require.InDelta(t, 5, streams[0]["storedBytes"], 0)

	out = c.ok("DescribeLogGroups", obj{kLogGroupNamePrefix: groupA})
	require.InDelta(t, 5, list(t, out, "logGroups")[0]["storedBytes"], 0)

	c.ok("DeleteLogStream", obj{kLogGroupName: groupA, kLogStreamName: streamA})
	c.fail("DeleteLogStream", obj{kLogGroupName: groupA, kLogStreamName: streamA}, errFound,
		"The specified log stream does not exist.")
	c.ok("DeleteLogGroup", obj{kLogGroupName: groupA})
	c.fail("DeleteLogGroup", obj{kLogGroupName: groupA}, errFound,
		"The specified log group does not exist.")
	c.fail("GetLogEvents", obj{kLogGroupName: groupA, kLogStreamName: streamA}, errFound,
		"The specified log group does not exist.")
}

// TestDescribePages pages groups and streams two at a time.
func TestDescribePages(t *testing.T) {
	c := newClient(t, logs.New())

	for _, name := range []string{"g3", "g1", "g2"} {
		c.ok("CreateLogGroup", obj{kLogGroupName: name})
	}

	for _, name := range []string{"s3", "s1", "s2"} {
		c.ok("CreateLogStream", obj{kLogGroupName: "g1", kLogStreamName: name})
	}

	out := c.ok("DescribeLogGroups", obj{kLimit: 2})
	require.Equal(t, []any{"g1", "g2"}, field(list(t, out, "logGroups"), kLogGroupName))

	out = c.ok("DescribeLogGroups", obj{kLimit: 2, kNextToken: out[kNextToken]})
	require.Equal(t, []any{"g3"}, field(list(t, out, "logGroups"), kLogGroupName))
	require.NotContains(t, out, kNextToken)

	out = c.ok("DescribeLogStreams", obj{kLogGroupName: "g1", kLimit: 2, "descending": true})
	require.Equal(t, []any{"s3", "s2"}, field(list(t, out, "logStreams"), kLogStreamName))

	out = c.ok("DescribeLogStreams", obj{kLogGroupName: "g1", kLimit: 2, "descending": true, kNextToken: out[kNextToken]})
	require.Equal(t, []any{"s1"}, field(list(t, out, "logStreams"), kLogStreamName))

	out = c.ok("ListLogGroups", obj{kLogGroupNamePattern: "g"})
	require.Equal(t, []any{"g1", "g2", "g3"}, field(list(t, out, "logGroups"), kLogGroupName))
}

// TestTags tags a group by name and by ARN.
func TestTags(t *testing.T) {
	c := newClient(t, logs.New())
	c.ok("CreateLogGroup", obj{kLogGroupName: groupA, kTags: obj{"a": "1"}})

	arn := "arn:aws:logs:us-east-1:000000000000:log-group:" + groupA

	c.ok("TagResource", obj{kResourceArn: arn + ":*", kTags: obj{"b": "2"}})
	c.ok("TagLogGroup", obj{kLogGroupName: groupA, kTags: obj{"c": "3"}})
	require.Equal(t, obj{"a": "1", "b": "2", "c": "3"}, c.ok("ListTagsForResource", obj{kResourceArn: arn})[kTags])

	c.ok("UntagResource", obj{kResourceArn: arn, kTagKeys: []string{"a", "b"}})
	c.ok("UntagLogGroup", obj{kLogGroupName: groupA, kTags: []string{"c"}})
	require.Equal(t, obj{}, c.ok("ListTagsLogGroup", obj{kLogGroupName: groupA})[kTags])
	require.Equal(t, obj{}, c.ok("ListTagsForResource", obj{kResourceArn: arn})[kTags])

	c.fail("ListTagsForResource", obj{kResourceArn: arn + "-missing"}, errFound, "")
	c.fail("TagResource", obj{kResourceArn: "arn:aws:sqs:us-east-1:000000000000:q", kTags: obj{"a": "1"}},
		errFound, "")
}

// TestRegionsAreApart keeps a group in the region it was made in.
func TestRegionsAreApart(t *testing.T) {
	c := newClient(t, logs.New())
	c.ok("CreateLogGroup", obj{kLogGroupName: groupA})

	c.region = euWest1
	require.Empty(t, list(t, c.ok("DescribeLogGroups", obj{}), "logGroups"))
	c.ok("CreateLogGroup", obj{kLogGroupName: groupA})

	out := c.ok("DescribeLogGroups", obj{})
	require.Equal(t, "arn:aws:logs:eu-west-1:000000000000:log-group:"+groupA, list(t, out, "logGroups")[0]["logGroupArn"])
}

// TestUnimplementedAnswers501 checks an operation outside the subset.
func TestUnimplementedAnswers501(t *testing.T) {
	c := newClient(t, logs.New())

	status, _ := c.call("PutMetricFilter", obj{kLogGroupName: groupA})
	require.Equal(t, http.StatusNotImplemented, status)
}

// TestEmptyMembersAreRefused sends each name, prefix, identifier, ARN, list
// element and tag key botocore gives a min length of 1 empty, to a group and stream that
// exist, and expects the length error, never a lookup.
func TestEmptyMembersAreRefused(t *testing.T) {
	c := newClient(t, logs.New())
	c.group(groupA, nameShared)

	arn := "arn:aws:logs:us-east-1:000000000000:log-group:" + groupA
	group, stream := obj{kLogGroupName: groupA}, obj{kLogGroupName: groupA, kLogStreamName: nameShared}

	with := func(base obj, member string, value any) obj {
		body := obj{member: value}
		for k, v := range base {
			if k != member {
				body[k] = v
			}
		}

		return body
	}

	for _, tc := range []struct {
		op, member string
		body       obj
	}{
		{opCreateLogGroup, kTags, obj{kLogGroupName: "/new", kTags: obj{"": "v"}}},
		{opCreateLogStream, kLogGroupName, with(stream, kLogGroupName, "")},
		{opDeleteLogGroup, kLogGroupName, with(group, kLogGroupName, "")},
		{opDeleteLogStream, kLogGroupName, with(stream, kLogGroupName, "")},
		{opDeleteLogStream, kLogStreamName, with(stream, kLogStreamName, "")},
		{opDeleteRetentionPolicy, kLogGroupName, with(group, kLogGroupName, "")},
		{opPutRetentionPolicy, kLogGroupName, obj{kLogGroupName: "", kRetentionInDays: 1}},
		{opDescribeLogGroups, kLogGroupNamePrefix, obj{kLogGroupNamePrefix: ""}},
		{opDescribeLogGroups, "logGroupIdentifiers", obj{"logGroupIdentifiers": []string{groupA, ""}}},
		{opDescribeLogStreams, kLogGroupName, with(group, kLogGroupName, "")},
		{opDescribeLogStreams, kLogGroupIdentifier, obj{kLogGroupIdentifier: ""}},
		{opDescribeLogStreams, kLogStreamNamePrefix, with(group, kLogStreamNamePrefix, "")},
		{opFilterLogEvents, kLogGroupName, with(group, kLogGroupName, "")},
		{opFilterLogEvents, kLogGroupIdentifier, obj{kLogGroupIdentifier: ""}},
		{opFilterLogEvents, kLogStreamNamePrefix, with(group, kLogStreamNamePrefix, "")},
		{opFilterLogEvents, kLogStreamNames, with(group, kLogStreamNames, []string{nameShared, ""})},
		{opGetLogEvents, kLogGroupName, with(stream, kLogGroupName, "")},
		{opGetLogEvents, kLogGroupIdentifier, obj{kLogGroupIdentifier: "", kLogStreamName: nameShared}},
		{opGetLogEvents, kLogStreamName, with(stream, kLogStreamName, "")},
		{opPutLogEvents, kLogGroupName, with(stream, kLogGroupName, "")},
		{opPutLogEvents, kLogStreamName, with(stream, kLogStreamName, "")},
		{opListTagsLogGroup, kLogGroupName, with(group, kLogGroupName, "")},
		{opTagLogGroup, kLogGroupName, obj{kLogGroupName: "", kTags: obj{"k": "v"}}},
		{opTagLogGroup, kTags, obj{kLogGroupName: groupA, kTags: obj{"": "v"}}},
		{opUntagLogGroup, kLogGroupName, obj{kLogGroupName: "", kTags: []string{"k"}}},
		{opUntagLogGroup, kTags, obj{kLogGroupName: groupA, kTags: []string{""}}},
		{opListTagsForResource, kResourceArn, obj{kResourceArn: ""}},
		{opTagResource, kResourceArn, obj{kResourceArn: "", kTags: obj{"k": "v"}}},
		{opTagResource, kTags, obj{kResourceArn: arn, kTags: obj{"": "v"}}},
		{opUntagResource, kResourceArn, obj{kResourceArn: "", kTagKeys: []string{"k"}}},
		{opUntagResource, kTagKeys, obj{kResourceArn: arn, kTagKeys: []string{""}}},
	} {
		t.Run(tc.op+" "+tc.member, func(t *testing.T) {
			c.t = t
			if tc.op == opPutLogEvents {
				tc.body[kLogEvents] = []obj{{kTimestamp: now(), kMessage: "m"}}
			}

			c.fail(tc.op, tc.body, errParam, "1 validation error detected: Value '' at '"+tc.member+
				"' failed to satisfy constraint: Member must have length greater than or equal to 1")
		})
	}

	c.t = t
	_, out := c.call("ListTagsLogGroup", group)
	require.Empty(t, out[kTags])
}
