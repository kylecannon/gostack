package lambda

import (
	"bytes"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/kylecannon/gostack/internal/protocol/awsjson"
	"github.com/kylecannon/gostack/internal/request"
)

// urlHostMarker is what a function URL's host holds, and all LocalStack's
// data-plane rule looks for (service_router.py custom_host_addressing_rules).
const urlHostMarker = ".lambda-url."

// opInvokeURL is the operation a function URL's call is recorded as. It
// changes no state.
const opInvokeURL = "InvokeFunctionUrl"

// urlRegion is AWS_REGION_REGEX, which the URL router asks of the host's
// region label.
var urlRegion = regexp.MustCompile(`^(us(-gov)?|ap|ca|cn|eu|sa)-(central|(north|south)?(east|west)?)-\d$`)

// urlStreamSeparator parts a streamed response's metadata from its body.
const urlStreamSeparator = "\x00\x00\x00\x00\x00\x00\x00\x00"

// routeDefault is the event's route key and stage.
const routeDefault = "$default"

// contentJSON is the media type of JSON.
const contentJSON = "application/json"

// urlTimeLayout is TIMESTAMP_READABLE_FORMAT with LocalStack's +0000.
const urlTimeLayout = "02/Jan/2006:15:04:05 +0000"

// claimHost reports whether a request to host is a function URL's.
func claimHost(host string) bool {
	return strings.Contains(host, urlHostMarker)
}

// urlEvent is the event a function URL's call hands the function, its
// members in the order LocalStack's event_for_lambda_url writes them.
type urlEvent struct {
	Version               string            `json:"version"`
	RouteKey              string            `json:"routeKey"`
	RawPath               string            `json:"rawPath"`
	RawQueryString        string            `json:"rawQueryString"`
	Headers               map[string]string `json:"headers"`
	QueryStringParameters map[string]string `json:"queryStringParameters"`
	RequestContext        urlRequestContext `json:"requestContext"`
	Body                  *string           `json:"body,omitzero"`
	IsBase64Encoded       bool              `json:"isBase64Encoded"`
}

type urlRequestContext struct {
	AccountID    string  `json:"accountId"`
	APIID        string  `json:"apiId"`
	DomainName   string  `json:"domainName"`
	DomainPrefix string  `json:"domainPrefix"`
	HTTP         urlHTTP `json:"http"`
	RequestID    string  `json:"requestId"`
	RouteKey     string  `json:"routeKey"`
	Stage        string  `json:"stage"`
	Time         string  `json:"time"`
	TimeEpoch    int64   `json:"timeEpoch"`
}

type urlHTTP struct {
	Method    string `json:"method"`
	Path      string `json:"path"`
	Protocol  string `json:"protocol"`
	SourceIP  string `json:"sourceIp"`
	UserAgent string `json:"userAgent"`
}

// urlIgnoredHeaders are the request headers the event leaves out.
var urlIgnoredHeaders = map[string]bool{
	"connection": true, "x-localstack-tgt-api": true, "x-localstack-request-url": true,
}

// serveURL answers a call to a function URL as LocalStack's FunctionUrlRouter
// does: it finds the URL by its id among every account's functions in the
// host's region, runs the function with the call as its event and answers
// what the function returned.
func (p *Provider) serveURL(w http.ResponseWriter, rc *request.Context) {
	rc.Operation = opInvokeURL
	r := rc.Request

	id, fnARN := p.urlOf(r.Host)
	if fnARN == "" {
		w.Header().Set("Content-Type", contentJSON)
		w.Header().Set("X-Amzn-Errortype", accessDeniedCode)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"Message":null}`)

		return
	}

	body, ae := readURLBody(r)
	if ae != nil {
		writeURLError(w, rc, ae)

		return
	}

	event, err := json.Marshal(p.urlEventOf(id, r, body))
	if err != nil {
		writeURLError(w, rc, awserr.Internal("write the event"))

		return
	}

	res, err := p.invokeARN(r.Context(), fnARN, event, rc.RequestID)
	if err != nil {
		writeURLError(w, rc, err)

		return
	}

	if res.failed {
		writeText(w, http.StatusBadGateway, "Internal Server Error")

		return
	}

	writeURLResult(w, res.payload, rc.RequestID)
}

// readURLBody reads a URL call's body as every buffered json body is read
// (protocol.ReadRequest): within GOSTACK_MAX_REQUEST_BODY after any gzip
// decoding, and charged to the bodies in flight.
func readURLBody(r *http.Request) ([]byte, *awserr.Error) {
	body, err := protocol.ReadRequest(r)

	switch {
	case errors.Is(err, protocol.ErrBusy):
		return nil, protocol.ThrottledJSON()
	case protocol.OverBody(len(body)) || errors.Is(err, protocol.ErrBodyLong):
		return nil, protocol.BodyTooLarge()
	case err != nil:
		return nil, &awserr.Error{
			Code: "BadRequest", Message: "The request body could not be read.",
			StatusCode: http.StatusBadRequest, Fault: awserr.FaultSender,
		}
	}

	return body, nil
}

// writeURLError answers an error that kept a URL's call from a result.
func writeURLError(w http.ResponseWriter, rc *request.Context, err error) {
	ae, ok := errors.AsType[*awserr.Error](err)
	if !ok {
		ae = &awserr.Error{
			Code: "ServiceException", Message: "Internal error while executing lambda: " + err.Error(),
			StatusCode: http.StatusInternalServerError, Fault: awserr.FaultReceiver,
		}
	}

	awsjson.WriteError(w, rc.Request, rc.RequestID, ae, awsjson.ErrorOptions{ContentType: contentJSON})
}

// writeText answers status with a plain text body, as werkzeug's Response
// does by default.
func writeText(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// urlOf reads a function URL's host: the URL's id, and the ARN of the
// function it invokes, empty when no URL has the id in the host's region.
func (p *Provider) urlOf(host string) (string, string) {
	h, _, err := net.SplitHostPort(host)
	if err == nil {
		host = h
	}

	id, rest, _ := strings.Cut(host, urlHostMarker)
	region, _, _ := strings.Cut(rest, ".")

	if !urlRegion.MatchString(region) {
		return id, ""
	}

	return id, p.urlFunction(id, region)
}

// urlFunction is the ARN the URL with id in region invokes, empty when there
// is none. Ids are matched without regard to case, as hosts are.
func (p *Provider) urlFunction(id, region string) string {
	found := ""

	p.states.Range(func(_, r string, s *State) bool {
		if r != region {
			return true
		}

		s.mu.RLock()
		defer s.mu.RUnlock()

		for _, fn := range s.functions {
			for _, u := range fn.URLs {
				if strings.EqualFold(u.ID, id) {
					found = u.FunctionARN
				}
			}
		}

		return true
	})

	return found
}

// urlEventOf is the event of a call to the URL with id.
func (p *Provider) urlEventOf(id string, r *http.Request, body []byte) *urlEvent {
	now := p.now().UTC()

	sourceIP, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		sourceIP = r.RemoteAddr
	}

	query := map[string]string{}
	for name, values := range r.URL.Query() {
		query[name] = strings.Join(values, ",")
	}

	event := &urlEvent{
		Version: "2.0", RouteKey: routeDefault, RawPath: r.URL.Path, RawQueryString: r.URL.RawQuery,
		Headers: p.urlHeaders(r, sourceIP, len(body)), QueryStringParameters: query,
		RequestContext: urlRequestContext{
			AccountID: "anonymous", APIID: id, DomainName: r.Host, DomainPrefix: id,
			HTTP: urlHTTP{
				Method: r.Method, Path: r.URL.Path, Protocol: "HTTP/1.1", SourceIP: sourceIP,
				UserAgent: r.Header.Get("User-Agent"),
			},
			RequestID: randomUUID(), RouteKey: routeDefault, Stage: routeDefault,
			Time: now.Format(urlTimeLayout), TimeEpoch: now.UnixMilli(),
		},
	}

	if len(body) > 0 {
		contentType := strings.ToLower(r.Header.Get("Content-Type"))
		text := strings.Contains(contentType, "text") || strings.Contains(contentType, "json") ||
			strings.Contains(contentType, "xml")

		s := string(body)
		if !text || !isASCII(body) {
			s = base64.StdEncoding.EncodeToString(body)
			event.IsBase64Encoded = true
		}

		event.Body = &s
	}

	return event
}

// urlHeaders are the event's headers: the call's, in lower case, and those
// LocalStack adds for the TLS and the proxy AWS ends a call in.
func (p *Provider) urlHeaders(r *http.Request, sourceIP string, size int) map[string]string {
	headers := make(map[string]string, len(r.Header))
	for name, values := range r.Header {
		lower := strings.ToLower(name)
		if !urlIgnoredHeaders[lower] {
			headers[lower] = strings.Join(values, ",")
		}
	}

	headers["host"] = r.Host
	if _, ok := headers["content-length"]; !ok && size > 0 {
		headers["content-length"] = strconv.Itoa(size)
	}

	_, port, err := net.SplitHostPort(p.settings().Host)
	if err != nil {
		port = ""
	}

	headers["x-amzn-tls-cipher-suite"] = "ECDHE-RSA-AES128-GCM-SHA256"
	headers["x-amzn-tls-version"] = "TLSv1.2"
	headers["x-forwarded-proto"] = "http"
	headers["x-forwarded-for"] = sourceIP
	headers["x-forwarded-port"] = port

	return headers
}

// isASCII reports whether b holds only ASCII bytes.
func isASCII(b []byte) bool {
	for _, c := range b {
		if c >= utf8.RuneSelf {
			return false
		}
	}

	return true
}

// urlResult is a function's result read as an HTTP response.
type urlResult struct {
	status  int
	headers [][2]string
	body    []byte
}

// writeURLResult answers a function's result as LocalStack's
// lambda_result_to_response does.
func writeURLResult(w http.ResponseWriter, payload []byte, requestID string) {
	res, err := readURLResult(payload)
	if err != nil {
		writeText(w, http.StatusInternalServerError, "Internal Server Error")

		return
	}

	h := w.Header()
	h.Set("Content-Type", contentJSON)
	h.Set("X-Amzn-Requestid", requestID)
	h.Set("X-Amzn-Trace-Id", randomUUID())

	for _, kv := range res.headers {
		h.Set(kv[0], kv[1])
	}

	h.Set("Content-Length", strconv.Itoa(len(res.body)))
	w.WriteHeader(res.status)
	_, _ = w.Write(res.body)
}

// errURLResult is a result that cannot be read as a response.
var errURLResult = errors.New("the function's result is not a response")

// readURLResult reads a function's result: a JSON string is the body, an
// object may carry statusCode, headers, body and isBase64Encoded, and
// anything else is the body as compact JSON. A result that is not JSON is the
// body, or a streamed response's metadata and body.
func readURLResult(payload []byte) (urlResult, error) {
	res := urlResult{status: http.StatusOK}

	raw := jsontext.Value(bytes.TrimSpace(payload))
	if !raw.IsValid() {
		meta, body, streamed := strings.Cut(string(payload), urlStreamSeparator)
		if !streamed {
			res.body = payload

			return res, nil
		}

		raw = jsontext.Value(meta)
		if !raw.IsValid() || raw.Kind() != '{' {
			return res, errURLResult
		}

		var members map[string]jsontext.Value

		err := json.Unmarshal(raw, &members, jsontext.AllowDuplicateNames(true))
		if err != nil {
			return res, errURLResult
		}

		quoted, _ := json.Marshal(body)
		members["body"] = quoted

		return objectResult(res, raw, members)
	}

	switch raw.Kind() {
	case '"':
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return res, errURLResult
		}

		res.body = []byte(s)

		return res, nil
	case '{':
		var members map[string]jsontext.Value

		err := json.Unmarshal(raw, &members, jsontext.AllowDuplicateNames(true))
		if err != nil {
			return res, errURLResult
		}

		return objectResult(res, raw, members)
	default:
		compact, err := pyDumpsCompact(raw)
		if err != nil {
			return res, errURLResult
		}

		res.body = compact

		return res, nil
	}
}

// objectResult reads a result that is a JSON object, raw, with its members.
func objectResult(res urlResult, raw jsontext.Value, members map[string]jsontext.Value) (urlResult, error) {
	if h, ok := members["headers"]; ok && h.Kind() == '{' {
		var headers map[string]jsontext.Value

		if json.Unmarshal(h, &headers, jsontext.AllowDuplicateNames(true)) == nil {
			for name, value := range headers {
				res.headers = append(res.headers, [2]string{name, pyStr(value)})
			}
		}
	}

	if code, ok := members["statusCode"]; ok {
		status, err := pyInt(code)
		if err != nil {
			return res, err
		}

		if status < 100 || status > 999 {
			return res, errURLResult
		}

		res.status = status
	}

	body, err := objectBody(raw, members)
	if err != nil {
		return res, err
	}

	res.body = body

	return res, nil
}

// objectBody is the body of a result that is a JSON object: the object as
// compact JSON when it has no body member, a body that is an object as
// Python's json.dumps writes it, a string as it is or base64-decoded, and
// anything else as compact JSON.
func objectBody(raw jsontext.Value, members map[string]jsontext.Value) ([]byte, error) {
	body, ok := members["body"]

	var (
		out []byte
		err error
	)

	switch {
	case !ok:
		out, err = pyDumpsCompact(raw)
	case body.Kind() == '{':
		out, err = pyDumps(body)
	case body.Kind() == 'n':
		return nil, nil
	case body.Kind() == '"':
		var s string

		err = json.Unmarshal(body, &s)
		out = []byte(s)

		if err == nil && truthy(members["isBase64Encoded"]) {
			out, err = base64.StdEncoding.DecodeString(s)
		}
	default:
		out, err = pyDumpsCompact(body)
	}

	if err != nil {
		return nil, errURLResult
	}

	return out, nil
}

// truthy is Python's truth of a JSON value: false, null, 0 and "" are false.
func truthy(v jsontext.Value) bool {
	switch v.Kind() {
	case 0, 'n', 'f':
		return false
	case '"':
		return string(v) != `""`
	case '0':
		n, err := strconv.ParseFloat(string(v), 64)

		return err != nil || n != 0
	case '{':
		return string(bytes.Join(bytes.Fields(v), nil)) != "{}"
	case '[':
		return string(bytes.Join(bytes.Fields(v), nil)) != "[]"
	default:
		return true
	}
}

// pyStr is Python's str of a JSON value, as werkzeug writes a header value.
func pyStr(v jsontext.Value) string {
	switch v.Kind() {
	case '"':
		var s string
		_ = json.Unmarshal(v, &s)

		return s
	case 't':
		return "True"
	case 'f':
		return "False"
	case 'n':
		return "None"
	default:
		return string(v)
	}
}

// pyInt is Python's int of a statusCode: a number, cut to an integer, or a
// string that holds one.
func pyInt(v jsontext.Value) (int, error) {
	switch v.Kind() {
	case '0':
		n, err := strconv.ParseFloat(string(v), 64)
		if err != nil || math.IsInf(n, 0) {
			return 0, errURLResult
		}

		return int(n), nil
	case '"':
		var s string
		if json.Unmarshal(v, &s) != nil {
			return 0, errURLResult
		}

		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil {
			return 0, errURLResult
		}

		return n, nil
	case 't':
		return 1, nil
	case 'f':
		return 0, nil
	default:
		return 0, errURLResult
	}
}
