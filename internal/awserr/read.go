package awserr

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"strconv"
	"strings"
)

// Read is the error an AWS error answer carries, as a client reads it back:
// the code, the message, the status and the awsQueryCompatible code.
//
// The code is the X-Amzn-Errortype header, else a json body's "__type" or
// "code", else an XML body's Error/Code, whether the Error element is the
// root (S3) or sits under ErrorResponse (query). A namespace before '#' and a
// detail after ':' are dropped. The message is a json body's "message" or
// "Message", or the XML Error/Message. When nothing names a code, the code is
// the status as a number, as botocore fills it; when the body is empty or
// not a document either, the message is what untypedMessage gives.
func Read(status int, header http.Header, body []byte) *Error {
	e := &Error{StatusCode: status}

	trimmed := bytes.TrimSpace(body)
	document := false

	switch {
	case len(trimmed) > 0 && trimmed[0] == '<':
		e.Code, e.Message, document = readXML(trimmed)
	case len(trimmed) > 0:
		e.Code, e.Message, document = readJSON(trimmed)
	default:
	}

	if v := header.Get("X-Amzn-Errortype"); v != "" {
		e.Code = v
	}

	e.Code = bareCode(e.Code)

	if e.Code == "" {
		e.Code = strconv.Itoa(status)

		if !document && e.Message == "" {
			e.Message = untypedMessage(status, header, trimmed)
		}
	}

	if q := header.Get("X-Amzn-Query-Error"); q != "" {
		e.QueryCode, _, _ = strings.Cut(q, ";")
	}

	return e
}

// untypedMessage is the message of an answer whose body is empty or not a
// document, as botocore's parsers give it: a json answer keeps the body as
// it came, "" when empty (BaseJSONParser), and the XML protocols take the
// status's reason phrase (_do_generic_error_parsing).
func untypedMessage(status int, header http.Header, body []byte) string {
	if strings.Contains(header.Get("Content-Type"), "json") {
		return string(body)
	}

	return http.StatusText(status)
}

// bareCode is code without a namespace before '#' and a detail after ':'.
func bareCode(code string) string {
	if i := strings.LastIndexByte(code, '#'); i >= 0 {
		code = code[i+1:]
	}

	code, _, _ = strings.Cut(code, ":")

	return code
}

func readJSON(body []byte) (code, message string, document bool) {
	var failure struct {
		Type     string `json:"__type"`
		Code     string `json:"code"`
		Message  string `json:"message"`
		MessageU string `json:"Message"`
	}

	// A body that is not an object leaves the fields empty.
	document = json.Unmarshal(body, &failure) == nil

	code = failure.Type
	if code == "" {
		code = failure.Code
	}

	message = failure.Message
	if message == "" {
		message = failure.MessageU
	}

	return code, message, document
}

// xmlError is the error document of the XML protocols: <Error> at the root,
// or <ErrorResponse><Error>.
type xmlError struct {
	Code    string    `xml:"Code"`
	Message string    `xml:"Message"`
	Error   *xmlInner `xml:"Error"`
}

// xmlInner is the Error element under ErrorResponse.
type xmlInner struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func readXML(body []byte) (code, message string, document bool) {
	var doc xmlError

	// A body that is not an error document leaves the fields empty.
	document = xml.Unmarshal(body, &doc) == nil

	if doc.Error != nil {
		return doc.Error.Code, doc.Error.Message, document
	}

	return doc.Code, doc.Message, document
}

// Untyped reports whether the answer named no code, so that Code is only its
// status.
func (e *Error) Untyped() bool {
	return e.Code == strconv.Itoa(e.StatusCode)
}
