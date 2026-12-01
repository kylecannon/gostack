package query

import (
	"net/http"

	"github.com/kylecannon/gostack/internal/awserr"
)

// Envelope names the parts of the XML wrapped around one response.
type Envelope struct {
	// Action is the operation name; the root element is <Action>Response.
	Action string
	// Namespace is the xmlns of the root element. It is empty for none.
	Namespace string
	// Result is the name of the element that holds the output members. It is
	// empty when the operation has no output, and then only ResponseMetadata
	// follows the root.
	Result string
	// RequestID goes in ResponseMetadata and the x-amzn-RequestId header.
	RequestID string
	// EscapeQuotes is the Writer option of the same name.
	EscapeQuotes bool
}

// WriteResponse writes a successful response. encode, when not nil, writes the
// members of the output inside the Result element.
func WriteResponse(w http.ResponseWriter, env *Envelope, encode func(*Writer)) {
	xw := getWriter(Options{EscapeQuotes: env.EscapeQuotes})

	xw.buf = append(xw.buf, xmlDeclaration...)
	openRoot(xw, env.Action+"Response", env.Namespace)

	if env.Result != "" {
		xw.Open(env.Result)

		if encode != nil {
			encode(xw)
		}

		xw.Close(env.Result)
	}

	writeMetadata(xw, env.RequestID)
	xw.Close(env.Action + "Response")

	sendAndPut(w, http.StatusOK, env.RequestID, xw)
}

// WriteError writes err as an ErrorResponse. Code is the error's QueryCode
// when it has one, and Type is written only for a sender fault, as LocalStack
// does. The status is err's StatusCode, or 500 when that is zero.
func WriteError(w http.ResponseWriter, env *Envelope, err *awserr.Error) {
	WriteModeledError(w, env, err, nil)
}

// WriteModeledError is WriteError for an error whose shape has members besides
// its message: encode, when not nil, writes them after RequestId, as children
// of ErrorResponse. That is where LocalStack writes them
// (_add_additional_error_tags in serializer.py) and where botocore's query
// parser reads a modeled error's members from.
func WriteModeledError(w http.ResponseWriter, env *Envelope, err *awserr.Error, encode func(*Writer)) {
	xw := getWriter(Options{EscapeQuotes: env.EscapeQuotes})

	xw.buf = append(xw.buf, xmlDeclaration...)
	openRoot(xw, "ErrorResponse", env.Namespace)
	xw.Open("Error")

	code := err.Code
	if err.QueryCode != "" {
		code = err.QueryCode
	}

	xw.String("Code", code)

	if err.Message != "" {
		xw.String("Message", err.Message)
	}

	if err.Fault == awserr.FaultSender {
		xw.String("Type", "Sender")
	}

	xw.Close("Error")
	xw.String("RequestId", env.RequestID)

	if encode != nil {
		encode(xw)
	}

	xw.Close("ErrorResponse")

	status := err.StatusCode
	if status == 0 {
		status = http.StatusInternalServerError
	}

	sendAndPut(w, status, env.RequestID, xw)
}

func openRoot(xw *Writer, name, namespace string) {
	xw.buf = append(xw.buf, '<')
	xw.buf = append(xw.buf, name...)

	if namespace != "" {
		xw.buf = append(xw.buf, ` xmlns="`...)
		xw.escape(namespace)
		xw.buf = append(xw.buf, '"')
	}

	xw.buf = append(xw.buf, '>')
}

func writeMetadata(xw *Writer, requestID string) {
	xw.Open("ResponseMetadata")
	xw.String("RequestId", requestID)
	xw.Close("ResponseMetadata")
}

// sendAndPut sends what xw wrote, then gives xw and its buffers back to the
// pool, but only when the Write returned no error. A Write that failed may not
// be done with the slice: on an HTTP/2 stream reset mid-body, the handler's
// Write returns while the connection can still be framing it, and a buffer
// given back then could be filled by the next response as it goes out. Such a
// Writer, small buffer included, is left to the collector, as is one whose
// encode panicked.
func sendAndPut(w http.ResponseWriter, status int, requestID string, xw *Writer) {
	if send(w, status, requestID, xw.buf) {
		putWriter(xw)
	}
}

// send writes the headers by assigning the map directly: Header.Set would
// canonicalize x-amzn-RequestId, and clients see the case LocalStack sends.
// It reports whether the body's Write returned no error.
func send(w http.ResponseWriter, status int, requestID string, body []byte) bool {
	h := w.Header()
	h["Content-Type"] = []string{"text/xml"}
	h["x-amzn-RequestId"] = []string{requestID}

	w.WriteHeader(status)

	_, err := w.Write(body)

	return err == nil
}
