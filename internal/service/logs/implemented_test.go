package logs_test

import (
	"testing"

	logsapi "github.com/kylecannon/gostack/internal/api/logs"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/kylecannon/gostack/internal/service/logs"
	"github.com/stretchr/testify/require"
)

// Test_implemented holds what GET /_gostack/services reports for CloudWatch
// Logs: the 18 operations of groups, streams, events, retention and tags, and
// the others that answer 501 through the generated Unimplemented.
func Test_implemented(t *testing.T) {
	reg := logs.New().Registration()

	implemented, ok := service.Implemented(reg.Handler, logsapi.Operations, logsapi.OperationMethod)
	require.True(t, ok, "the registration must hand GET /_gostack/services its handler")
	require.ElementsMatch(t, []string{
		"CreateLogGroup", "CreateLogStream", "DeleteLogGroup", "DeleteLogStream", "DeleteRetentionPolicy",
		"DescribeLogGroups", "DescribeLogStreams", "FilterLogEvents", "GetLogEvents", "ListLogGroups",
		"ListTagsForResource", "ListTagsLogGroup", "PutLogEvents", "PutRetentionPolicy", "TagLogGroup",
		"TagResource", "UntagLogGroup", "UntagResource",
	}, implemented)

	// A few of the 501s: metric and subscription filters, queries, exports.
	for _, operation := range []string{
		"PutMetricFilter", "PutSubscriptionFilter", "StartQuery", "CreateExportTask", "PutResourcePolicy",
	} {
		require.Contains(t, logsapi.Operations, operation)
		require.NotContains(t, implemented, operation)
	}
}
