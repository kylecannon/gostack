package client

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/protocol/model"
	"github.com/kylecannon/gostack/internal/pyjson"
)

// Protocols, as a model's metadata names them.
const (
	protoJSON     = "json"
	protoQuery    = "query"
	protoRestJSON = "rest-json"
	protoRestXML  = "rest-xml"
)

// errNotObject is the error of a structure given a value that is not one.
var errNotObject = errors.New("'NoneType' object has no attribute 'items'")

// errNotBytes is the error of a blob given null, base64's TypeError.
var errNotBytes = errors.New("a bytes-like object is required, not 'NoneType'")

// errNullTimestamp is the error of a timestamp given null, as botocore's
// parse_timestamp raises it.
//
//nolint:staticcheck // botocore's text.
var errNullTimestamp = errors.New(`Invalid timestamp "None": Parser must be a string or character stream, not NoneType`)

// errNotList is the error of a list given null.
var errNotList = errors.New("'NoneType' object is not iterable")

// ErrEventStream is the error of an operation that answers an event stream,
// which this client cannot read; it refuses it before the call runs.
var ErrEventStream = errors.New("the answer is an event stream, which this client cannot read")

// eventStream is ErrEventStream naming op when op's answer has an event
// stream member, nil otherwise.
func (s *Service) eventStream(op *model.Operation) error {
	sh := s.Shape(op.Output)
	if sh == nil {
		return nil
	}

	for i := range sh.Members {
		if m := s.Shape(&sh.Members[i]); m != nil && m.EventStream {
			return fmt.Errorf("%s of %s: %w", op.Name, s.name, ErrEventStream)
		}
	}

	return nil
}

// Request is the inproc call of op with params, normalised, in account and
// region.
func (s *Service) Request(op *model.Operation, params any, account, region string) (inproc.Call, error) {
	md := s.Metadata

	err := s.eventStream(op)
	if err != nil {
		return inproc.Call{}, err
	}

	call := inproc.Call{
		Account: account, Region: region, Service: md.SigningName, Method: http.MethodPost, Path: "/",
	}

	if call.Service == "" {
		call.Service = md.EndpointPrefix
	}

	in, _ := params.(*pyjson.Object)
	if in == nil {
		in = pyjson.NewObject()
	}

	in = withTokens(in, s.Shape(op.Input))

	switch md.Protocol {
	case protoJSON:
		call.Target = md.TargetPrefix + "." + op.Name
		call.ContentType = "application/x-amz-json-" + md.JSONVersion

		var body any

		body, err = s.jsonValue(in, s.Shape(op.Input), unixTimestamp)
		if err == nil {
			call.Body = []byte(pyjson.Compact(body))
		}
	case protoQuery:
		form := url.Values{"Action": {op.Name}, "Version": {md.APIVersion}}
		err = s.queryValue(form, "", in, s.Shape(op.Input))
		call.ContentType = "application/x-www-form-urlencoded; charset=utf-8"
		call.Body = []byte(form.Encode())
	case protoRestJSON, protoRestXML:
		err = s.restRequest(&call, op, in)
	default:
		err = fmt.Errorf("the %s protocol of %s is not supported", md.Protocol, s.name)
	}

	return call, err
}

// Timestamp formats.
const (
	unixTimestamp = "unixTimestamp"
	iso8601       = "iso8601"
	rfc822        = "rfc822"
)

// keyError is the KeyError botocore raises for a parameter its shape lacks.
func keyError(name string) error {
	return errors.New("'" + name + "'")
}

// jsonValue is v as botocore's JSON serializer writes it for sh: members by
// their serialized names, without the null ones; blobs in base64; timestamps
// in the format given.
func (s *Service) jsonValue(v any, sh *model.Shape, tsFormat string) (any, error) {
	if sh == nil || sh.Document || sh.JSONValue {
		return v, nil
	}

	switch sh.Type {
	case model.TypeStructure:
		o, ok := v.(*pyjson.Object)
		if !ok {
			return nil, errNotObject
		}

		return s.jsonStructure(o, sh, tsFormat)
	case model.TypeList:
		return s.jsonList(v, sh, tsFormat)
	case model.TypeMap:
		o, ok := v.(*pyjson.Object)
		if !ok {
			return nil, errNotObject
		}

		out := pyjson.NewObject()

		for _, k := range o.Keys() {
			x, _ := o.Get(k)

			jv, err := s.jsonValue(x, s.Shape(sh.Value), tsFormat)
			if err != nil {
				return nil, err
			}

			out.Set(k, jv)
		}

		return out, nil
	case model.TypeBlob:
		if v == nil {
			return nil, errNotBytes
		}

		return base64.StdEncoding.EncodeToString(blobBytes(v)), nil
	case model.TypeTimestamp:
		t, err := timestampOf(v)
		if err != nil {
			return nil, err
		}

		return formatTimestamp(t, tsFormat), nil
	default:
		return v, nil
	}
}

// jsonList is the list v as jsonValue writes it.
func (s *Service) jsonList(v any, sh *model.Shape, tsFormat string) (any, error) {
	if v == nil {
		return nil, errNotList
	}

	l, _ := v.([]any)
	out := make([]any, 0, len(l))

	for _, e := range l {
		jv, err := s.jsonValue(e, s.Shape(sh.Member), tsFormat)
		if err != nil {
			return nil, err
		}

		out = append(out, jv)
	}

	return out, nil
}

// withTokens is in with a new UUID for each idempotency token member of sh it
// lacks, as botocore's generate_idempotent_uuid fills them.
func withTokens(in *pyjson.Object, sh *model.Shape) *pyjson.Object {
	if sh == nil {
		return in
	}

	for i := range sh.Members {
		m := &sh.Members[i]
		if !m.IdempotencyToken {
			continue
		}

		if _, ok := in.Get(m.Name); ok {
			continue
		}

		if out, ok := pyjson.Copy(in).(*pyjson.Object); ok {
			in = out
		}

		in.Set(m.Name, newToken())
	}

	return in
}

// jsonStructure is o as the JSON serializer writes a structure of shape sh.
func (s *Service) jsonStructure(o *pyjson.Object, sh *model.Shape, tsFormat string) (*pyjson.Object, error) {
	out := pyjson.NewObject()

	for _, k := range o.Keys() {
		m := sh.Lookup(k)
		if m == nil {
			return nil, keyError(k)
		}

		// botocore sends a null scalar as null, which a service reads as
		// absent, and fails on a null it walks, encodes or parses.
		x, _ := o.Get(k)
		if x == nil && !failsOnNull(s.Shape(m)) {
			continue
		}

		jv, err := s.jsonValue(x, s.Shape(m), memberFormat(m, s.Shape(m), tsFormat))
		if err != nil {
			return nil, err
		}

		out.Set(serializedName(m), jv)
	}

	return out, nil
}

// failsOnNull reports whether botocore's JSON serializer fails on a null of
// shape sh: a structure, list or map it walks, a blob it encodes in base64, a
// timestamp it parses.
func failsOnNull(sh *model.Shape) bool {
	if sh == nil || sh.Document || sh.JSONValue {
		return false
	}

	switch sh.Type {
	case model.TypeStructure, model.TypeList, model.TypeMap, model.TypeBlob, model.TypeTimestamp:
		return true
	default:
		return false
	}
}

// memberFormat is the timestamp format of a member: its own, its shape's, or
// the protocol's default.
func memberFormat(r *model.Ref, sh *model.Shape, def string) string {
	switch {
	case r.TimestampFormat != "":
		return r.TimestampFormat
	case sh != nil && sh.TimestampFormat != "":
		return sh.TimestampFormat
	default:
		return def
	}
}

// serializedName is the name a member goes by on the wire.
func serializedName(m *model.Ref) string {
	if m.LocationName != "" {
		return m.LocationName
	}

	return m.Name
}

// blobBytes is v as the bytes of a blob: a string's UTF-8, a blob as it is,
// anything else as its compact JSON.
func blobBytes(v any) []byte {
	switch t := v.(type) {
	case []byte:
		return t
	case string:
		return []byte(t)
	default:
		return []byte(pyjson.Compact(v))
	}
}

// timestampOf reads a timestamp parameter as botocore's
// parse_to_aware_datetime does: epoch seconds, or an ISO 8601 text.
func timestampOf(v any) (time.Time, error) {
	switch t := v.(type) {
	case nil:
		return time.Time{}, errNullTimestamp
	case int64:
		return time.Unix(t, 0).UTC(), nil
	case float64:
		sec, frac := math.Modf(t)

		return time.Unix(int64(sec), int64(frac*float64(time.Second))).UTC(), nil
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02", time.RFC1123} {
			p, err := time.Parse(layout, t)
			if err == nil {
				return p.UTC(), nil
			}
		}

		n, err := strconv.ParseFloat(t, 64)
		if err == nil {
			return timestampOf(n)
		}

		return time.Time{}, errors.New("Invalid timestamp \"" + t + "\"")
	default:
		//nolint:staticcheck // botocore's text.
		return time.Time{}, fmt.Errorf("Invalid type for timestamp: %s", pyjson.Compact(v))
	}
}

// formatTimestamp writes t in a serializer's format.
func formatTimestamp(t time.Time, format string) any {
	switch format {
	case unixTimestamp:
		return t.Unix()
	case rfc822:
		return t.Format(http.TimeFormat)
	default:
		if t.Nanosecond() != 0 {
			return t.Format("2006-01-02T15:04:05.000000Z")
		}

		return t.Format("2006-01-02T15:04:05Z")
	}
}

// scalarText is a scalar as the query and rest serializers write it.
func scalarText(v any, sh *model.Shape, tsFormat string) (string, error) {
	switch sh.Type {
	case model.TypeBoolean:
		if b, ok := v.(bool); ok {
			return strconv.FormatBool(b), nil
		}
	case model.TypeBlob:
		return base64.StdEncoding.EncodeToString(blobBytes(v)), nil
	case model.TypeTimestamp:
		t, err := timestampOf(v)
		if err != nil {
			return "", err
		}

		return fmt.Sprint(formatTimestamp(t, tsFormat)), nil
	default:
	}

	if s, ok := v.(string); ok {
		return s, nil
	}

	return pyjson.Compact(v), nil
}

// queryValue adds v to form under prefix as botocore's query serializer does.
func (s *Service) queryValue(form url.Values, prefix string, v any, sh *model.Shape) error {
	if sh == nil {
		return nil
	}

	switch sh.Type {
	case model.TypeStructure:
		o, ok := v.(*pyjson.Object)
		if !ok {
			return errNotObject
		}

		for _, k := range o.Keys() {
			// botocore finds the member before it reads the value.
			m := sh.Lookup(k)
			if m == nil {
				return keyError(k)
			}

			x, _ := o.Get(k)
			if x == nil {
				continue
			}

			err := s.queryValue(form, joinPrefix(prefix, serializedName(m)), x, s.Shape(m))
			if err != nil {
				return err
			}
		}
	case model.TypeList:
		l, _ := v.([]any)

		return s.queryList(form, prefix, l, sh)
	case model.TypeMap:
		o, ok := v.(*pyjson.Object)
		if !ok {
			return errNotObject
		}

		return s.queryMap(form, prefix, o, sh)
	default:
		text, err := scalarText(v, sh, memberFormat(&model.Ref{}, sh, iso8601))
		if err != nil {
			return err
		}

		form.Set(prefix, text)
	}

	return nil
}

// queryList adds a list to form: prefix.member.N, or prefix.N flattened; an
// empty list is prefix with no value.
func (s *Service) queryList(form url.Values, prefix string, l []any, sh *model.Shape) error {
	if len(l) == 0 {
		form.Set(prefix, "")

		return nil
	}

	listPrefix := prefix + "." + nameOr(sh.Member, "member")
	if sh.Flattened {
		listPrefix = prefix
		if sh.Member != nil && sh.Member.LocationName != "" {
			listPrefix = replaceLast(prefix, sh.Member.LocationName)
		}
	}

	for i, e := range l {
		err := s.queryValue(form, listPrefix+"."+strconv.Itoa(i+1), e, s.Shape(sh.Member))
		if err != nil {
			return err
		}
	}

	return nil
}

// queryMap adds a map to form: prefix.entry.N.key and prefix.entry.N.value,
// without the entry flattened.
func (s *Service) queryMap(form url.Values, prefix string, o *pyjson.Object, sh *model.Shape) error {
	full := prefix + ".entry"
	if sh.Flattened {
		full = prefix
	}

	for i, k := range o.Keys() {
		x, _ := o.Get(k)
		at := full + "." + strconv.Itoa(i+1) + "."
		form.Set(at+nameOr(sh.Key, "key"), k)

		err := s.queryValue(form, at+nameOr(sh.Value, "value"), x, s.Shape(sh.Value))
		if err != nil {
			return err
		}
	}

	return nil
}

func joinPrefix(prefix, name string) string {
	if prefix == "" {
		return name
	}

	return prefix + "." + name
}

func nameOr(r *model.Ref, def string) string {
	if r != nil && r.LocationName != "" {
		return r.LocationName
	}

	return def
}

func replaceLast(prefix, name string) string {
	i := strings.LastIndexByte(prefix, '.')
	if i < 0 {
		return name
	}

	return prefix[:i+1] + name
}
