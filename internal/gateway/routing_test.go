package gateway_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/kylecannon/gostack/internal/request"
	"github.com/kylecannon/gostack/internal/service"
	"github.com/stretchr/testify/assert"
)

const (
	nameLambda  = "lambda"
	nameBedrock = "bedrock"
)

// echoService answers with the name of the service that got the call.
func echoService(w http.ResponseWriter, rc *request.Context) {
	_, _ = io.WriteString(w, rc.Service)
}

// Test_Gateway_unsignedQueryRequests is LocalStack's service_router.py step 5:
// a query request with no signature and no Version goes to the service that has
// the Action.
func Test_Gateway_unsignedQueryRequests(t *testing.T) {
	sqsReg := sqsRegistration(echoService)
	sqsReg.Metadata.Operations = []string{"ListQueues", "SendMessage"}

	stsReg := stsRegistration(echoService)
	stsReg.Metadata.Operations = []string{opGetCallerIdentity}

	g := newGateway(t, newSettings(), []service.Registration{sqsReg, stsReg})

	tests := []struct {
		name       string
		give       *http.Request
		wantStatus int
		wantBody   string
	}{
		{
			name: "ListQueues in the body goes to sqs",
			give: newRequest(t, http.MethodPost, "http://localhost:4566/", "Action=ListQueues",
				map[string]string{headerType: formType}),
			wantStatus: http.StatusOK,
			wantBody:   nameSQS,
		},
		{
			name:       "ListQueues in the query string goes to sqs",
			give:       newRequest(t, http.MethodGet, "http://localhost:4566/?Action=ListQueues", "", nil),
			wantStatus: http.StatusOK,
			wantBody:   nameSQS,
		},
		{
			name: "GetCallerIdentity goes to sts",
			give: newRequest(t, http.MethodPost, "http://localhost:4566/", "Action="+opGetCallerIdentity,
				map[string]string{headerType: formType}),
			wantStatus: http.StatusOK,
			wantBody:   nameSTS,
		},
		{
			name: "an Action nobody has is not found",
			give: newRequest(t, http.MethodPost, "http://localhost:4566/", "Action=NoSuchOperation",
				map[string]string{headerType: formType}),
			wantStatus: http.StatusNotFound,
			wantBody:   `{"message": "Not Found"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := call(t, g.Handler(), tt.give)

			assert.Equal(t, tt.wantStatus, resp.StatusCode)
			assert.Equal(t, tt.wantBody, body)
		})
	}
}

// Test_Gateway_serviceNotEnabled is the answer of LocalStack's ServiceLoader
// (aws/handlers/service_plugin.py) to a call for a service it has but does not
// run: 501 InternalFailure, in the protocol of that service.
func Test_Gateway_serviceNotEnabled(t *testing.T) {
	g := newGateway(t, newSettings(), []service.Registration{sqsRegistration(okServe), stsRegistration(okServe)})

	notEnabled := func(name string) string {
		return "Service '" + name + "' is not enabled: gostack does not implement it"
	}

	tests := []struct {
		name        string
		give        *http.Request
		wantType    string
		wantBody    string
		wantService string
	}{
		{
			name: "json service",
			give: newRequest(t, http.MethodPost, "http://localhost:4566/", "{}", map[string]string{
				headerAuth:   signed("test", usEast1, "dynamodb"),
				headerTarget: "DynamoDB_20120810.ListTables",
				headerType:   jsonType,
			}),
			wantType: contentAmzJSON,
			wantBody: `{"__type":"InternalFailure","message":"` + notEnabled("dynamodb") + `"}`,
		},
		{
			name: "json service told apart by its target when the signing name is shared",
			give: newRequest(t, http.MethodPost, "http://localhost:4566/", "{}", map[string]string{
				headerAuth:   signed("test", usEast1, "dynamodb"),
				headerTarget: "DynamoDBStreams_20120810.ListStreams",
				headerType:   jsonType,
			}),
			wantType: contentAmzJSON,
			wantBody: `{"__type":"InternalFailure","message":"` + notEnabled("dynamodbstreams") + `"}`,
		},
		{
			name: "rest-json service",
			give: newRequest(t, http.MethodGet, "http://localhost:4566/2015-03-31/functions", "", map[string]string{
				headerAuth: signed("test", usEast1, "lambda"),
			}),
			wantType: contentJSON,
			wantBody: `{"__type":"InternalFailure","message":"` + notEnabled("lambda") + `"}`,
		},
		{
			name: "query service",
			give: newRequest(t, http.MethodPost, "http://localhost:4566/", "Action=ListUsers&Version=2010-05-08",
				map[string]string{headerAuth: signed("test", usEast1, "iam"), headerType: formType}),
			wantType:    contentXML,
			wantService: "iam",
		},
		{
			// s3control shares the signing name; LocalStack's custom rule sends
			// any other path to s3 (service_router.py:204).
			name: "rest-xml service",
			give: newRequest(t, http.MethodPost, "http://localhost:4566/", "", map[string]string{
				headerAuth: signed("test", usEast1, nameS3),
			}),
			wantType:    contentXML,
			wantService: nameS3,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := call(t, g.Handler(), tt.give)

			assert.Equal(t, http.StatusNotImplemented, resp.StatusCode)
			assert.Equal(t, tt.wantType, resp.Header.Get(headerType))
			assert.Equal(t, []string{valueTrue}, rawHeader(resp.Header, "x-localstack"))
			assert.NotEmpty(t, rawHeader(resp.Header, "x-amzn-RequestId"))

			if tt.wantBody != "" {
				assert.JSONEq(t, tt.wantBody, body)
				assert.Equal(t, "InternalFailure", resp.Header.Get("X-Amzn-Errortype"))

				return
			}

			assert.Contains(t, body, "<Code>InternalFailure</Code><Message>"+notEnabled(tt.wantService)+"</Message>")
			assert.Contains(t, body, "<ErrorResponse>")
		})
	}
}

// Test_Gateway_serviceNotEnabledBeforeFallback is service_router.py:374-379: a
// call signed for a service LocalStack has and gostack does not run is that
// service's, even when s3's Fallback would claim every request.
func Test_Gateway_serviceNotEnabledBeforeFallback(t *testing.T) {
	s3, served := s3Registration()
	s3.Fallback = func(*http.Request) bool { return true }

	g := newGateway(t, newSettings(), []service.Registration{sqsRegistration(okServe), stsRegistration(okServe), s3})

	tests := []struct {
		name        string
		give        *http.Request
		wantService string
	}{
		{
			name: "lambda",
			give: newRequest(t, http.MethodGet, "http://localhost:4566/2015-03-31/functions/f", "", map[string]string{
				headerAuth: signed("test", usEast1, "lambda"),
			}),
			wantService: "lambda",
		},
		{
			name: "dynamodb through the aws cli",
			give: newRequest(t, http.MethodPost, "http://localhost:4566/", "{}", map[string]string{
				headerAuth:   signed("test", usEast1, "dynamodb"),
				headerTarget: "DynamoDB_20120810.ListTables",
				headerType:   jsonType,
				"User-Agent": "aws-cli/2.15.0 Python/3.11",
			}),
			wantService: "dynamodb",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := call(t, g.Handler(), tt.give)

			assert.Equal(t, http.StatusNotImplemented, resp.StatusCode)
			assert.Contains(t, body, "Service '"+tt.wantService+"' is not enabled: gostack does not implement it")
			assert.Zero(t, served.Load(), "s3 never serves it")
		})
	}

	t.Run("a call signed for a service neither knows is not S3's", func(t *testing.T) {
		resp, body := call(t, g.Handler(), newRequest(t, http.MethodGet, "http://localhost:4566/foundation-models", "",
			map[string]string{headerAuth: signed("test", usEast1, nameBedrock)}))

		assert.Equal(t, http.StatusNotImplemented, resp.StatusCode)
		assert.Equal(t, []string{contentJSON}, resp.Header.Values(headerType))
		assert.JSONEq(t,
			`{"__type":"InternalFailure","message":"Service 'bedrock' is not enabled: gostack does not implement it"}`,
			body)
		assert.Zero(t, served.Load(), "s3 never serves it")
	})

	t.Run("an unsigned call still reaches the Fallback", func(t *testing.T) {
		resp, _ := call(t, g.Handler(), newRequest(t, http.MethodGet, "http://localhost:4566/bucket/key", "", nil))

		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, int64(1), served.Load())
	})
}

// Test_Gateway_serviceNotImplementedLoggedOnce: the first call to each service
// gostack does not implement is logged, once, however many arrive at once.
func Test_Gateway_serviceNotImplementedLoggedOnce(t *testing.T) {
	const callsEach = 20

	log := &recordLog{}
	previous := slog.Default()

	slog.SetDefault(slog.New(log))
	t.Cleanup(func() { slog.SetDefault(previous) })

	g := newGateway(t, newSettings(), []service.Registration{sqsRegistration(okServe), stsRegistration(okServe)})

	var calls sync.WaitGroup

	for range callsEach {
		for _, signing := range []string{nameLambda, nameBedrock} {
			calls.Go(func() {
				r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost:4566/x", nil)
				r.Header.Set(headerAuth, signed("test", usEast1, signing))

				w := httptest.NewRecorder()
				g.Handler().ServeHTTP(w, r)
				assert.Equal(t, http.StatusNotImplemented, w.Code)
			})
		}
	}

	calls.Wait()

	log.mu.Lock()
	defer log.mu.Unlock()

	logged := map[string]int{}

	for _, record := range log.records {
		if record.Level != slog.LevelWarn {
			continue
		}

		record.Attrs(func(attr slog.Attr) bool {
			if attr.Key == "service" {
				logged[attr.Value.String()]++
			}

			return true
		})
	}

	assert.Equal(t, map[string]int{nameLambda: 1, nameBedrock: 1}, logged)
}
