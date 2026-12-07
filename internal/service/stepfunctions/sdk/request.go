package sdk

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
	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl"
)

// Protocols, as a model's metadata names them.
const (
	protoJSON     = "json"
	protoQuery    = "query"
	protoRestJSON = "rest-json"
	protoRestXML  = "rest-xml"
)

// blob is a parameter as the bytes botocore sends for a blob shape.
type blob []byte

// errNotObject is the error of a structure given a value that is not one.
var errNotObject = errors.New("'NoneType' object has no attribute 'items'")

// errNotList is the error of a list given null.
var errNotList = errors.New("'NoneType' object is not iterable")

// Normalize is params as LocalStack's StateTaskService._to_boto_request
// leaves them for op: each key that names a member of the input, compared in
// snake case, renamed to the member and moved last; a string member that is
// not a string written as its JSON; a blob member that is not bytes written
// as its compact JSON. Structures are read inside structures and lists, never
// inside maps, and a list's strings stay as they are. params is not changed.
func (s *Service) Normalize(op *model.Operation, params any) any {
	out := asl.Copy(params)

	o, ok := out.(*asl.Object)
	if !ok || op.Input == nil {
		return out
	}

	s.toRequest(o, s.Shape(op.Input))

	return out
}

func (s *Service) toRequest(params *asl.Object, sh *model.Shape) {
	if sh == nil || sh.Type != model.TypeStructure {
		return
	}

	bind := make(map[string]*model.Ref, len(sh.Members))
	for i := range sh.Members {
		bind[asl.SnakeCase(sh.Members[i].Name)] = &sh.Members[i]
	}

	for _, k := range append([]string(nil), params.Keys()...) {
		m := bind[asl.SnakeCase(k)]
		if m == nil {
			continue
		}

		v, _ := params.Get(k)
		params.Delete(k)
		params.Set(m.Name, s.toRequestValue(v, s.Shape(m)))
	}
}

func (s *Service) toRequestValue(v any, sh *model.Shape) any {
	if sh == nil {
		return v
	}

	switch sh.Type {
	case model.TypeStructure:
		if o, ok := v.(*asl.Object); ok {
			s.toRequest(o, sh)
		}
	case model.TypeList:
		if l, ok := v.([]any); ok {
			for _, e := range l {
				// LocalStack drops what the call returns: only structures change.
				_ = s.toRequestValue(e, s.Shape(sh.Member))
			}
		}
	case model.TypeString:
		if _, ok := v.(string); !ok {
			return asl.Spaced(v)
		}
	case model.TypeBlob:
		if _, ok := v.(blob); !ok {
			return blob(asl.Compact(v))
		}
	default:
	}

	return v
}

// Request is the inproc call of op with params, normalised, in account and
// region.
func (s *Service) Request(op *model.Operation, params any, account, region string) (inproc.Call, error) {
	md := s.Metadata
	call := inproc.Call{
		Account: account, Region: region, Service: md.SigningName, Method: http.MethodPost, Path: "/",
	}

	if call.Service == "" {
		call.Service = md.EndpointPrefix
	}

	in, _ := params.(*asl.Object)
	if in == nil {
		in = asl.NewObject()
	}

	in = withTokens(in, s.Shape(op.Input))

	var err error

	switch md.Protocol {
	case protoJSON:
		call.Target = md.TargetPrefix + "." + op.Name
		call.ContentType = "application/x-amz-json-" + md.JSONVersion

		var body any

		body, err = s.jsonValue(in, s.Shape(op.Input), unixTimestamp)
		if err == nil {
			call.Body = []byte(asl.Compact(body))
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
		o, ok := v.(*asl.Object)
		if !ok {
			return nil, errNotObject
		}

		return s.jsonStructure(o, sh, tsFormat)
	case model.TypeList:
		return s.jsonList(v, sh, tsFormat)
	case model.TypeMap:
		o, ok := v.(*asl.Object)
		if !ok {
			return nil, errNotObject
		}

		out := asl.NewObject()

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
func withTokens(in *asl.Object, sh *model.Shape) *asl.Object {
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

		if out, ok := asl.Copy(in).(*asl.Object); ok {
			in = out
		}

		in.Set(m.Name, asl.NewUUID())
	}

	return in
}

// jsonStructure is o as the JSON serializer writes a structure of shape sh.
func (s *Service) jsonStructure(o *asl.Object, sh *model.Shape, tsFormat string) (*asl.Object, error) {
	out := asl.NewObject()

	for _, k := range o.Keys() {
		m := sh.Lookup(k)
		if m == nil {
			return nil, keyError(k)
		}

		// botocore sends a null scalar as null, which a service reads as
		// absent, and fails on a null structure, map or list.
		x, _ := o.Get(k)
		if x == nil && !container(s.Shape(m)) {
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

// container reports whether sh holds other values: a structure, list or map
// botocore walks, which it cannot do with a null.
func container(sh *model.Shape) bool {
	if sh == nil || sh.Document || sh.JSONValue {
		return false
	}

	return sh.Type == model.TypeStructure || sh.Type == model.TypeList || sh.Type == model.TypeMap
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
	case blob:
		return t
	case string:
		return []byte(t)
	default:
		return []byte(asl.Compact(v))
	}
}

// timestampOf reads a timestamp parameter as botocore's
// parse_to_aware_datetime does: epoch seconds, or an ISO 8601 text.
func timestampOf(v any) (time.Time, error) {
	switch t := v.(type) {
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
		return time.Time{}, fmt.Errorf("Invalid type for timestamp: %s", asl.Compact(v))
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

	return asl.Compact(v), nil
}

// queryValue adds v to form under prefix as botocore's query serializer does.
func (s *Service) queryValue(form url.Values, prefix string, v any, sh *model.Shape) error {
	if sh == nil {
		return nil
	}

	switch sh.Type {
	case model.TypeStructure:
		o, ok := v.(*asl.Object)
		if !ok {
			return errNotObject
		}

		for _, k := range o.Keys() {
			x, _ := o.Get(k)
			if x == nil {
				continue
			}

			m := sh.Lookup(k)
			if m == nil {
				return keyError(k)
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
		o, ok := v.(*asl.Object)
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
func (s *Service) queryMap(form url.Values, prefix string, o *asl.Object, sh *model.Shape) error {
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
