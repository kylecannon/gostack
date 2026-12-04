package main

import "github.com/kylecannon/gostack/internal/protocol/rest"

// serviceOptions are the per-service facts the botocore model does not state,
// taken from how LocalStack behaves.
type serviceOptions struct {
	// QueryModel is the path, relative to the specs directory, of the model that
	// describes the query protocol when the botocore model does not. SQS is json
	// in botocore, and LocalStack serves the query protocol from its own model.
	QueryModel string
	// EscapeQuotes writes a double quote in query response text as &quot;, which
	// SQS does and other services do not.
	EscapeQuotes bool
	// QueryAliases makes the query decoder accept a list or map member under its
	// own name as well as its locationName, as SQS's does: "Attribute.1" and
	// "Attributes.1", "Tag.1" and "Tags.1".
	QueryAliases bool
	// QueryOverBody answers a json body over the request cap, or one that
	// decodes into more than its budget, with the query protocol's
	// MalformedQueryString, as SQS does in both its protocols (the SQS developer
	// API tests record it). Without it a body over the cap answers 413
	// RequestEntityTooLarge, and a decode that passes its budget answers
	// awsjson.ErrTooLarge.
	QueryOverBody bool
	// StatusOverBody answers a json body over the request cap with the bare
	// status the LocalStack image sends: 413 with the body {"__type":"413"} and
	// no message, as its DynamoDB does (its HTTP server refuses the body before
	// any service sees it). Without it, and without QueryOverBody, a body over
	// the cap answers 413 RequestEntityTooLarge with a message. A decode that
	// passes its budget keeps awsjson.ErrTooLarge either way.
	StatusOverBody bool
	// MissingParam is the error a missing required member gives. A nil value
	// means the generic ValidationError.
	MissingParam *missingParam
	// S3Errors writes rest-xml errors in S3's envelope, <Error> with no
	// <ErrorResponse> around it, instead of the generic one.
	S3Errors bool
	// HostRoutes names, by operation, the host prefix that tells a rest
	// operation apart from another one bound to the same request: S3's
	// ListDirectoryBuckets and ListBuckets are both GET /.
	HostRoutes map[string]string
	// ResponseRoots renames the root element of a rest-xml response body,
	// keyed by the name the model gives that root.
	ResponseRoots map[string]string
	// ResponseNamespace is the default namespace the root element of every
	// rest-xml response body declares, in place of the model's.
	ResponseNamespace string
	// BodyTime is the format a rest-xml body timestamp in iso8601, the body
	// default, is written in instead.
	BodyTime string
	// Unions gives every structure with the union trait a MembersSet method,
	// which counts the members set, for the handler's exactly-one check.
	Unions bool
	// UnionShapes are structures the model does not mark as unions that the
	// service treats as one, and that get MembersSet as well: DynamoDB's
	// AttributeValue.
	UnionShapes []string
	// EncodedShapes are shapes whose value an operation output can carry
	// already encoded as json (docs/architecture.md, "Pre-encoded values"). A
	// member of an encoded struct whose shape is one of them, or a list or map
	// that holds one, gets a sibling field, its Go name with JSON appended,
	// that holds awsjson.Encoded in place of each such value. A json service
	// only; a shape no member reaches fails generation.
	EncodedShapes []string
	// RawMembers are members of an operation input, "Input.Member" in the
	// model's names, that the generated reader leaves as json: the input gets a
	// sibling field, the member's Go name with JSON appended, that holds the
	// member's json as a view of the request body, and the member itself stays
	// nil (docs/architecture.md, "Raw input members"). The member must be a
	// map; another member of the same type is decoded as ever. A json
	// service only; an entry that is no such member fails generation.
	RawMembers []string
	// Validation gives every operation input a Validate method that checks the
	// model traits its Checks list and answers every failure at once in AWS's
	// "N validation errors detected" message. The generated dispatch never
	// calls it: the service's handler does, where LocalStack makes the check.
	// A nil value keeps the first-missing-member check ServeValidated runs.
	Validation *validation
}

// validation is which constraints a service checks and how it reports the
// ones a request breaks.
type validation struct {
	// Code is the error code, ValidationException when empty.
	Code string
	// Checks lists, keyed by "Shape.Member" in the model's own names, the
	// traits of that member the generated checks enforce, each pinned by the
	// snapshot its comment names. Every other trait goes unchecked: the model
	// does not show that AWS enforces it, or how AWS answers, and LocalStack
	// runs no general model validation. A key that is not a model shape and
	// member, an unknown trait bit, an entry the generator cannot check, or
	// one no operation input reaches, fails generation.
	Checks map[string]check
	// Enums replaces, keyed by enum shape, the value list a failed enum check
	// prints, where AWS prints another order or set than the model's. A key
	// that is no shape, or that no listed enum check uses, fails generation.
	Enums map[string]enumText
}

// check is a set of the traits of one member the generated checks enforce.
type check uint8

const (
	checkRequired check = 1 << iota
	checkPattern
	checkMin
	checkMax
	checkEnum

	// checkAll is every trait the generator knows how to check.
	checkAll = checkRequired | checkPattern | checkMin | checkMax | checkEnum
)

// enumText is the value list an enum check prints in place of the model's.
type enumText struct {
	Values []string
	// Narrow makes the check accept only Values, for an enum where AWS
	// rejects a value the model lists.
	Narrow bool
}

// missingParam names the error for a missing required member.
type missingParam struct {
	Code      string
	QueryCode string
}

// serviceTable lists the services the generator knows. A later service adds an
// entry here and a name to the Makefile's gen target.
var serviceTable = map[string]serviceOptions{
	"sqs": {
		QueryModel:   "localstack/sqs-query/2012-11-05/service-2.json",
		EscapeQuotes: true,
		QueryAliases: true,
		// The SQS developer API tests record MalformedQueryString for a body
		// over the cap in both protocols.
		QueryOverBody: true,
		// query_api.py raises MissingRequiredParameterException, which the query
		// serializer reports as MissingParameter.
		MissingParam: &missingParam{Code: "MissingRequiredParameterException", QueryCode: "MissingParameter"},
	},
	"sts": {},
	"dynamodb": {
		// The image answers a body over 16 MiB with 413 and {"__type": "413"}
		// (checked with 16.5 MiB and 17 MiB PutItem bodies).
		StatusOverBody: true,
		// An AttributeValue sets exactly one of its members, which the model
		// does not say: DynamoDB answers a ValidationException for none or two.
		UnionShapes: []string{"AttributeValue"},
		// A stored item can be written straight from its json: GetItem's Item,
		// Query's and Scan's Items, BatchGetItem's Responses.
		EncodedShapes: []string{"AttributeMap"},
		// A put packs its item straight from the request's json.
		RawMembers: []string{"PutItemInput.Item"},
		Validation: &validation{Checks: map[string]check{
			// test_dynamodb_execute_statement_empy_parameter, invalid-param-error.
			"ExecuteStatementInput.Parameters": checkMin,
			// test_kinesis_streaming_destination_crud, update-bad-precision.
			"UpdateKinesisStreamingConfiguration.ApproximateCreationDateTimePrecision": checkEnum,
		}},
	},
	"dynamodbstreams": {
		// A record's images are stored packed, and GetRecords writes them
		// straight from their json: StreamRecord's NewImage, OldImage and Keys.
		EncodedShapes: []string{"AttributeMap"},
	},
	// test_sns.py's platform-application and message-attribute snapshots
	// answer ValidationError, the query form of the code.
	"sns": {Validation: &validation{
		Code: "ValidationError",
		Checks: map[string]check{
			// test_create_platform_application_invalid_attributes[no-args].
			"CreatePlatformApplicationInput.Attributes": checkRequired,
			// test_set_platform_application_attributes_non_existing_app[no-args].
			"SetPlatformApplicationAttributesInput.Attributes": checkRequired,
			// test_set_platform_endpoint_attributes_invalid_attributes[Empty].
			"SetEndpointAttributesInput.Attributes": checkRequired,
			// test_empty_or_wrong_message_attributes, fully_missing_data_type and
			// batch-fully_missing_data_type.
			"MessageAttributeValue.DataType": checkRequired,
		},
	}},
	"kms": {Validation: &validation{Checks: map[string]check{
		// test_kms.py::TestKMS::test_generate_random_invalid_number_of_bytes[0]
		// and [1025].
		"GenerateRandomRequest.NumberOfBytes": checkMin | checkMax,
		// test_create_key_with_invalid_tag_key[too_long_key] and
		// test_key_with_long_tag_value_raises_error.
		"Tag.TagKey":   checkMax,
		"Tag.TagValue": checkMax,
		// test_hmac_create_key_invalid_operations, create-hmac-key-invalid-spec
		// and create-hmac-key-invalid-key-usage.
		"CreateKeyRequest.KeySpec":  checkEnum,
		"CreateKeyRequest.KeyUsage": checkEnum,
		// test_invalid_generate_mac and test_invalid_verify_mac.
		"GenerateMacRequest.MacAlgorithm": checkEnum,
		"VerifyMacRequest.MacAlgorithm":   checkEnum,
		// test_derive_shared_secret, response-invalid-key-agreement-algo.
		"DeriveSharedSecretRequest.KeyAgreementAlgorithm": checkEnum,
		// test_plaintext_size_for_encrypt, invalid-plaintext-size-encrypt.
		"EncryptRequest.Plaintext": checkMax,
	}, Enums: map[string]enumText{
		// test_kms.py::TestKMS::test_hmac_create_key_invalid_operations,
		// create-hmac-key-invalid-key-usage: no KEY_AGREEMENT.
		"KeyUsageType": {Values: []string{"ENCRYPT_DECRYPT", "SIGN_VERIFY", "GENERATE_VERIFY_MAC"}},
		// The same test, create-hmac-key-invalid-spec: none of SM2, ML_DSA_*
		// or ECC_NIST_EDWARDS25519.
		"KeySpec": {Values: []string{
			"RSA_2048", "ECC_NIST_P384", "ECC_NIST_P256", "ECC_NIST_P521", "HMAC_384", "RSA_3072",
			"ECC_SECG_P256K1", "RSA_4096", "SYMMETRIC_DEFAULT", "HMAC_256", "HMAC_224", "HMAC_512",
		}},
		// test_kms.py::TestKMS::test_invalid_generate_mac, generate-mac, and
		// test_invalid_verify_mac, verify-mac.
		"MacAlgorithmSpec": {Values: []string{"HMAC_SHA_384", "HMAC_SHA_256", "HMAC_SHA_224", "HMAC_SHA_512"}},
	}}},
	"secretsmanager": {},
	"iam":            {},
	"ses":            {},
	"stepfunctions":  {},
	"ssm":            {Unions: true},
	// CloudWatch Logs reports a broken constraint as InvalidParameterException,
	// not ValidationException.
	"logs": {Validation: &validation{Code: "InvalidParameterException", Checks: map[string]check{
		// test_logs_events.py::TestLogsEvents::test_get_log_events_limit_validation.
		"GetLogEventsRequest.limit": checkMin | checkMax,
		// test_logs_filter_events.py::TestFilterLogEvents::test_filter_log_events_limit_validation.
		"FilterLogEventsRequest.limit": checkMin | checkMax,
		// botocore bounds a filter pattern at 1,024 characters. The pattern
		// parser recurses per parenthesis, so the bound also keeps its depth
		// small; without it one request of a million '(' ends the process.
		"FilterLogEventsRequest.filterPattern": checkMax,
		// botocore bounds both limits to 1..50. moto's describe_log_streams
		// raises the same InvalidParameterException over 50; LocalStack's own
		// describe_log_groups reads no limit (docs/compat.md).
		"DescribeLogGroupsRequest.limit":  checkMin | checkMax,
		"DescribeLogStreamsRequest.limit": checkMin | checkMax,
		// botocore gives every name, prefix, identifier and ARN a min length
		// of 1, and AWS refuses an empty one before it looks for the group.
		// moto reads them unchecked; CreateLogGroup and CreateLogStream check
		// the name they create in the handler, and refuseEmpty checks tag keys
		// and list elements, which these checks do not reach (docs/compat.md).
		"CreateLogStreamRequest.logGroupName":           checkMin,
		"DeleteLogGroupRequest.logGroupName":            checkMin,
		"DeleteLogStreamRequest.logGroupName":           checkMin,
		"DeleteLogStreamRequest.logStreamName":          checkMin,
		"DeleteRetentionPolicyRequest.logGroupName":     checkMin,
		"DescribeLogGroupsRequest.logGroupNamePrefix":   checkMin,
		"DescribeLogStreamsRequest.logGroupName":        checkMin,
		"DescribeLogStreamsRequest.logGroupIdentifier":  checkMin,
		"DescribeLogStreamsRequest.logStreamNamePrefix": checkMin,
		"FilterLogEventsRequest.logGroupName":           checkMin,
		"FilterLogEventsRequest.logGroupIdentifier":     checkMin,
		"FilterLogEventsRequest.logStreamNamePrefix":    checkMin,
		"GetLogEventsRequest.logGroupName":              checkMin,
		"GetLogEventsRequest.logGroupIdentifier":        checkMin,
		"GetLogEventsRequest.logStreamName":             checkMin,
		"ListTagsForResourceRequest.resourceArn":        checkMin,
		"ListTagsLogGroupRequest.logGroupName":          checkMin,
		"PutLogEventsRequest.logGroupName":              checkMin,
		"PutLogEventsRequest.logStreamName":             checkMin,
		"PutRetentionPolicyRequest.logGroupName":        checkMin,
		"TagLogGroupRequest.logGroupName":               checkMin,
		"TagResourceRequest.resourceArn":                checkMin,
		"UntagLogGroupRequest.logGroupName":             checkMin,
		"UntagResourceRequest.resourceArn":              checkMin,
	}}},
	"lambda": {},
	"s3": {
		// LocalStack's S3 serializer writes <Error><Code/><Message/><RequestId/>
		// with the error's own members after them, as AWS does.
		S3Errors: true,
		// botocore sends ListDirectoryBuckets to the s3express-control endpoint
		// (staticContextParams UseS3ExpressControlEndpoint), and nothing else in
		// the request differs from ListBuckets.
		HostRoutes: map[string]string{"ListDirectoryBuckets": "s3express-control."},
		// S3 does not name a response root after its output shape, and its
		// model does not say so. This is LocalStack's _RESPONSE_ROOT_TAGS
		// (serializer.py:2053), whole. For an output with a payload member the
		// payload's own element is the root, so the 14 such entries rename
		// nothing; the payload element already has the name they give.
		ResponseRoots: map[string]string{
			"CompleteMultipartUploadOutput":                  "CompleteMultipartUploadResult",
			"CopyObjectOutput":                               "CopyObjectResult",
			"CreateMultipartUploadOutput":                    "InitiateMultipartUploadResult",
			"DeleteObjectsOutput":                            "DeleteResult",
			"GetBucketAccelerateConfigurationOutput":         "AccelerateConfiguration",
			"GetBucketAclOutput":                             "AccessControlPolicy",
			"GetBucketAnalyticsConfigurationOutput":          "AnalyticsConfiguration",
			"GetBucketCorsOutput":                            "CORSConfiguration",
			"GetBucketEncryptionOutput":                      "ServerSideEncryptionConfiguration",
			"GetBucketIntelligentTieringConfigurationOutput": "IntelligentTieringConfiguration",
			"GetBucketInventoryConfigurationOutput":          "InventoryConfiguration",
			"GetBucketLifecycleOutput":                       "LifecycleConfiguration",
			"GetBucketLifecycleConfigurationOutput":          "LifecycleConfiguration",
			"GetBucketLoggingOutput":                         "BucketLoggingStatus",
			"GetBucketMetricsConfigurationOutput":            "MetricsConfiguration",
			"NotificationConfigurationDeprecated":            "NotificationConfiguration",
			"GetBucketOwnershipControlsOutput":               "OwnershipControls",
			"GetBucketPolicyStatusOutput":                    "PolicyStatus",
			"GetBucketReplicationOutput":                     "ReplicationConfiguration",
			"GetBucketRequestPaymentOutput":                  "RequestPaymentConfiguration",
			"GetBucketTaggingOutput":                         "Tagging",
			"GetBucketVersioningOutput":                      "VersioningConfiguration",
			"GetBucketWebsiteOutput":                         "WebsiteConfiguration",
			"GetObjectAclOutput":                             "AccessControlPolicy",
			"GetObjectLegalHoldOutput":                       "LegalHold",
			"GetObjectLockConfigurationOutput":               "ObjectLockConfiguration",
			"GetObjectRetentionOutput":                       "Retention",
			"GetObjectTaggingOutput":                         "Tagging",
			"GetObjectAttributesOutput":                      "GetObjectAttributesResponse",
			"GetPublicAccessBlockOutput":                     "PublicAccessBlockConfiguration",
			"ListBucketAnalyticsConfigurationsOutput":        "ListBucketAnalyticsConfigurationResult",
			"ListBucketInventoryConfigurationsOutput":        "ListInventoryConfigurationsResult",
			"ListBucketMetricsConfigurationsOutput":          "ListMetricsConfigurationsResult",
			"ListBucketsOutput":                              "ListAllMyBucketsResult",
			"ListMultipartUploadsOutput":                     "ListMultipartUploadsResult",
			"ListObjectsOutput":                              "ListBucketResult",
			"ListObjectsV2Output":                            "ListBucketResult",
			"ListObjectVersionsOutput":                       "ListVersionsResult",
			"ListPartsOutput":                                "ListPartsResult",
			"UploadPartCopyOutput":                           "CopyPartResult",
		},
		// LocalStack's S3 serializer declares this on every response root
		// (serializer.py:2096, :2209). The model has no metadata.xmlNamespace
		// and puts the namespace on no output shape, only on request members.
		//nolint:revive // an identifier, not a link.
		ResponseNamespace: "http://s3.amazonaws.com/doc/2006-03-01/",
		// S3 writes an iso8601 timestamp with ".000Z" (serializer.py:2212).
		BodyTime: rest.TimeS3,
	},
}
