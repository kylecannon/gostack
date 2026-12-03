package logs_test

// Strings the tests repeat. The linter wants a name for each one that appears
// three times or more in the package.
const (
	kLogGroupName        = "logGroupName"
	kLogStreamName       = "logStreamName"
	kLogStreamNames      = "logStreamNames"
	kLogEvents           = "logEvents"
	kLogGroupNamePattern = "logGroupNamePattern"
	kLogGroupNamePrefix  = "logGroupNamePrefix"
	kTimestamp           = "timestamp"
	kMessage             = "message"
	kLimit               = "limit"
	kNextToken           = "nextToken"
	kStartFromHead       = "startFromHead"
	kStartTime           = "startTime"
	kRetentionInDays     = "retentionInDays"
	kResourceArn         = "resourceArn"
	kTags                = "tags"

	sfnGroup   = "/aws/vendedlogs/states/sfn"
	euWest1    = "eu-west-1"
	nameShared = "shared"
	nameA10    = "a-10"
	nameA20    = "a-20"
	nameMiss   = "missing"
)
