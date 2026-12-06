package stepfunctions

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	sfnapi "github.com/kylecannon/gostack/internal/api/stepfunctions"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

// ListMapRuns lists the runs of the distributed Map states of an execution,
// in the order they started. Like LocalStack, it does not page.
func (p *Provider) ListMapRuns(ctx context.Context, in *sfnapi.ListMapRunsInput) (*sfnapi.ListMapRunsOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	e, err := c.executionOf(deref(in.ExecutionArn))
	if err != nil {
		return nil, err
	}

	runs := e.run.MapRuns()
	out := &sfnapi.ListMapRunsOutput{MapRuns: make([]sfnapi.MapRunListItem, 0, len(runs))}

	for _, r := range runs {
		item := sfnapi.MapRunListItem{
			ExecutionArn: new(r.ExecutionARN), MapRunArn: new(r.ARN), StateMachineArn: new(r.MachineARN),
			StartDate: &protocol.Time{Time: r.Start},
		}
		if !r.Stop.IsZero() {
			item.StopDate = &protocol.Time{Time: r.Stop}
		}

		out.MapRuns = append(out.MapRuns, item)
	}

	return out, nil
}

// DescribeMapRun describes the map run an ARN names, looked up in every
// execution of the caller's account and region.
func (p *Provider) DescribeMapRun(
	ctx context.Context, in *sfnapi.DescribeMapRunInput,
) (*sfnapi.DescribeMapRunOutput, error) {
	c, err := p.callOf(ctx)
	if err != nil {
		return nil, err
	}

	arn := deref(in.MapRunArn)

	s := c.state
	s.mu.Lock()
	runs := make([]*asl.Execution, 0, len(s.executions))

	for _, e := range s.executions {
		if e.run != nil {
			runs = append(runs, e.run)
		}
	}
	s.mu.Unlock()

	for _, x := range runs {
		i := slices.IndexFunc(x.MapRuns(), func(r asl.MapRun) bool { return r.ARN == arn })
		if i < 0 {
			continue
		}

		r := x.MapRuns()[i]
		//nolint:gosec // G115: a MaxConcurrency comes from a definition under 1 MiB and LocalStack keeps it an int.
		out := &sfnapi.DescribeMapRunOutput{
			MapRunArn: new(r.ARN), ExecutionArn: new(r.ExecutionARN), Status: new(r.Status),
			StartDate: &protocol.Time{Time: r.Start}, MaxConcurrency: new(int32(r.MaxConcurrency)),
			ToleratedFailurePercentage: new(r.ToleratedFailurePercentage),
			ToleratedFailureCount:      new(r.ToleratedFailureCount),
			ItemCounts:                 itemCounts(r.Items), ExecutionCounts: executionCounts(r.Executions),
		}
		if !r.Stop.IsZero() {
			out.StopDate = &protocol.Time{Time: r.Stop}
		}

		return out, nil
	}

	return nil, errResourceMissing
}

func itemCounts(n asl.MapRunCounts) *sfnapi.MapRunItemCounts {
	return &sfnapi.MapRunItemCounts{
		Aborted: new(n.Aborted), Failed: new(n.Failed), Pending: new(n.Pending), ResultsWritten: new(n.ResultsWritten),
		Running: new(n.Running), Succeeded: new(n.Succeeded), TimedOut: new(n.TimedOut), Total: new(n.Total),
	}
}

func executionCounts(n asl.MapRunCounts) *sfnapi.MapRunExecutionCounts {
	return &sfnapi.MapRunExecutionCounts{
		Aborted: new(n.Aborted), Failed: new(n.Failed), Pending: new(n.Pending), ResultsWritten: new(n.ResultsWritten),
		Running: new(n.Running), Succeeded: new(n.Succeeded), TimedOut: new(n.TimedOut), Total: new(n.Total),
	}
}

// s3Service is the signing name of the S3 calls a Map state makes.
const s3Service = "s3"

// S3 makes a Map state's S3 call through internal/inproc, in the execution's
// account and region, and answers with what boto3 hands LocalStack.
func (h host) S3(action string, parameters any) (any, error) {
	params, _ := parameters.(*asl.Object)
	if params == nil {
		params = asl.NewObject()
	}

	bucket := paramText(params, "Bucket")
	key := paramText(params, "Key")

	call := inproc.Call{Account: h.account, Region: h.region, Service: s3Service, Method: http.MethodGet}

	switch action {
	case "getObject":
		call.Path = "/" + bucket + "/" + key
	case "putObject":
		call.Method = http.MethodPut
		call.Path = "/" + bucket + "/" + key
		call.Body = []byte(paramText(params, "Body"))
	case "listObjectsV2":
		call.Path = "/" + bucket
		call.Query = listQuery(params)
	default:
		return nil, pyError("ValueError", "Unknown s3 action '"+camelToSnake(action)+"'.")
	}

	resp, err := h.p.logs.Do(context.Background(), call)
	if err != nil {
		return nil, pyError("ClientError", err.Error())
	}

	if !resp.OK() {
		return nil, s3Error(action, resp.Body)
	}

	switch action {
	case "getObject":
		return string(resp.Body), nil
	case "listObjectsV2":
		return listContents(resp.Body)
	default:
		return asl.NewObject(), nil
	}
}

// paramText is a parameter of an S3 call as text: a string as it is,
// anything else as JSON.
func paramText(params *asl.Object, name string) string {
	v, ok := params.Get(name)
	if !ok {
		return ""
	}

	if s, isStr := v.(string); isStr {
		return s
	}

	return asl.Compact(v)
}

// listQuery is the query of a ListObjectsV2 call with the parameters boto3
// takes for it.
func listQuery(params *asl.Object) url.Values {
	q := url.Values{"list-type": {"2"}}

	for name, field := range map[string]string{
		"Prefix": "prefix", "Delimiter": "delimiter", "MaxKeys": "max-keys", "StartAfter": "start-after",
		"ContinuationToken": "continuation-token", "EncodingType": "encoding-type",
	} {
		if _, ok := params.Get(name); ok {
			q.Set(field, paramText(params, name))
		}
	}

	return q
}

// listResult is the part of a ListObjectsV2 answer an ItemReader reads.
type listResult struct {
	Contents []listObject `xml:"Contents"`
}

// listObject is an object of a ListObjectsV2 answer.
type listObject struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
}

// listContents is the Contents of a ListObjectsV2 answer as boto3 parses it,
// each LastModified as Python's isoformat writes it. A listing with no
// objects has no Contents, which LocalStack fails on as a KeyError.
func listContents(body []byte) (any, error) {
	var r listResult

	err := xml.Unmarshal(body, &r)
	if err != nil {
		return nil, pyError("ClientError", "parse the listing: "+err.Error())
	}

	if len(r.Contents) == 0 {
		return nil, pyError("KeyError", "'Contents'")
	}

	items := make([]any, 0, len(r.Contents))

	for _, c := range r.Contents {
		modified := c.LastModified

		t, err := time.Parse(time.RFC3339, c.LastModified)
		if err == nil {
			modified = t.UTC().Format("2006-01-02T15:04:05") + "+00:00"
		}

		o := asl.NewObject()
		o.Set("Key", c.Key)
		o.Set("LastModified", modified)
		o.Set("ETag", c.ETag)
		o.Set("Size", c.Size)
		o.Set("StorageClass", c.StorageClass)
		items = append(items, o)
	}

	return items, nil
}

// s3ErrorBody is the error document of an S3 answer.
type s3ErrorBody struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

// s3Error is the botocore ClientError a failed S3 call raises.
func s3Error(action string, body []byte) error {
	var e s3ErrorBody

	// A body that is not an error document leaves Code empty.
	_ = xml.Unmarshal(body, &e)

	op := strings.ToUpper(action[:1]) + action[1:]

	return pyError("ClientError", "An error occurred ("+e.Code+") when calling the "+op+" operation: "+e.Message)
}

// camelToSnake is LocalStack's camel_to_snake_case of an API action.
func camelToSnake(s string) string {
	var b strings.Builder

	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}

			r += 'a' - 'A'
		}

		b.WriteRune(r)
	}

	return b.String()
}

// The fields of an ARN: arn:partition:service:region:account:resource.
const (
	arnRegion  = 3
	arnAccount = 4
)

// accountRegion are the account and region of an ARN.
func accountRegion(arn string) (string, string) {
	parts := strings.SplitN(arn, ":", arnFields)
	if len(parts) <= arnAccount {
		return "", ""
	}

	return parts[arnAccount], parts[arnRegion]
}

// pyError is the Python exception an S3 call of an ItemReader or a
// ResultWriter raises in LocalStack. asl reads its kind and text back as the
// cause of the failure, so it goes back unwrapped.
func pyError(kind, msg string) error {
	return asl.PyError(kind, msg) //nolint:wrapcheck // the exception is the failure's cause as LocalStack shows it.
}
