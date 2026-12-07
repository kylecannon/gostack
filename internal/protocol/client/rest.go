package client

import (
	"encoding/base64"
	"encoding/xml"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/kylecannon/gostack/internal/checksum"
	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/protocol/model"
	"github.com/kylecannon/gostack/internal/pyjson"
)

// restRequest fills call with op's request as botocore's rest serializers
// bind params: URI labels into the path, query members into the query,
// header members into headers, and the payload member, or the other members,
// into the body.
func (s *Service) restRequest(call *inproc.Call, op *model.Operation, in *pyjson.Object) error {
	call.Method = op.Method
	call.Header = http.Header{}
	call.Query = url.Values{}

	path, literal, _ := strings.Cut(op.RequestURI, "?")
	if literal != "" {
		lq, err := url.ParseQuery(literal)
		if err == nil {
			maps.Copy(call.Query, lq)
		}
	}

	sh := s.Shape(op.Input)
	body := pyjson.NewObject()
	labels := map[string]string{}

	for _, k := range in.Keys() {
		v, _ := in.Get(k)
		if v == nil {
			continue
		}

		if sh == nil {
			return keyError(k)
		}

		m := sh.Lookup(k)
		if m == nil {
			return keyError(k)
		}

		if m.Location == "" {
			body.Set(k, v)

			continue
		}

		err := s.bindMember(call, labels, m, v)
		if err != nil {
			return err
		}
	}

	call.Path = expandURI(path, labels)

	err := s.restBody(call, sh, body)
	if err != nil {
		return err
	}

	return requestChecksum(call, op, sh, in)
}

// requestChecksum adds the checksum botocore sends with an operation that
// takes one: of the algorithm in names, else CRC32 with the algorithm member
// set to it; none when a checksum header is set already.
func requestChecksum(call *inproc.Call, op *model.Operation, sh *model.Shape, in *pyjson.Object) error {
	if op.ChecksumMember == "" && !op.ChecksumRequired {
		return nil
	}

	for k := range call.Header {
		if strings.HasPrefix(strings.ToLower(k), checksumHeader) {
			return nil
		}
	}

	algorithm, named := checksum.CRC32, false

	if v, ok := in.Get(op.ChecksumMember); ok && v != nil {
		algorithm, named = scalarString(v), true
	}

	h := checksum.New(algorithm)
	if h == nil {
		return errors.New("Unsupported checksum algorithm: " + strings.ToLower(algorithm))
	}

	_, _ = h.Write(call.Body)
	call.Header.Set(checksumHeader+strings.ToLower(algorithm), checksum.Encode(h))

	if m := sh.Lookup(op.ChecksumMember); !named && m != nil && m.Location == model.LocationHeader {
		call.Header.Set(m.LocationName, checksum.CRC32)
	}

	return nil
}

// scalarString is v as Python's str gives it for a string: as it is, anything
// else as its JSON.
func scalarString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}

	return pyjson.Compact(v)
}

// checksumHeader prefixes the header of each request checksum algorithm.
const checksumHeader = "x-amz-checksum-"

// bindMember puts the member m, which a rest protocol binds outside the body,
// with its value v into its URI label, query string or headers.
func (s *Service) bindMember(call *inproc.Call, labels map[string]string, m *model.Ref, v any) error {
	msh := s.Shape(m)
	name := serializedName(m)

	var err error

	switch m.Location {
	case model.LocationURI:
		labels[name], err = scalarText(v, msh, iso8601)
	case model.LocationQuery:
		err = s.restQuery(call.Query, name, v, msh)
	case model.LocationHeader:
		err = restHeader(call.Header, name, v, m, msh)
	case model.LocationHeaders:
		if o, ok := v.(*pyjson.Object); ok {
			for _, hk := range o.Keys() {
				hv, _ := o.Get(hk)
				call.Header.Set(name+hk, pyjson.Compact(hv))

				if text, ok := hv.(string); ok {
					call.Header.Set(name+hk, text)
				}
			}
		}
	default:
	}

	return err
}

// expandURI fills the labels of a request URI template: {Name} and the
// greedy {Name+}, which keeps its slashes.
func expandURI(template string, labels map[string]string) string {
	var b strings.Builder

	for {
		i := strings.IndexByte(template, '{')
		if i < 0 {
			b.WriteString(template)

			return b.String()
		}

		j := strings.IndexByte(template[i:], '}')
		if j < 0 {
			b.WriteString(template)

			return b.String()
		}

		b.WriteString(template[:i])
		b.WriteString(labels[strings.TrimSuffix(template[i+1:i+j], "+")])
		template = template[i+j+1:]
	}
}

func (s *Service) restQuery(q url.Values, name string, v any, sh *model.Shape) error {
	switch sh.Type {
	case model.TypeList:
		l, _ := v.([]any)
		for _, e := range l {
			text, err := scalarText(e, s.Shape(sh.Member), iso8601)
			if err != nil {
				return err
			}

			q.Add(name, text)
		}
	case model.TypeMap:
		o, _ := v.(*pyjson.Object)
		for _, k := range o.Keys() {
			x, _ := o.Get(k)
			if l, ok := x.([]any); ok {
				for _, e := range l {
					q.Add(k, pyjson.Compact(e))
				}

				continue
			}

			text, _ := x.(string)
			q.Set(k, text)
		}
	default:
		text, err := scalarText(v, sh, memberFormat(&model.Ref{}, sh, iso8601))
		if err != nil {
			return err
		}

		q.Set(name, text)
	}

	return nil
}

func restHeader(h http.Header, name string, v any, r *model.Ref, sh *model.Shape) error {
	if r.JSONValue || sh.JSONValue {
		h.Set(name, base64.StdEncoding.EncodeToString([]byte(pyjson.Compact(v))))

		return nil
	}

	if sh.Type == model.TypeList {
		l, _ := v.([]any)
		parts := make([]string, 0, len(l))

		for _, e := range l {
			parts = append(parts, pyjson.Compact(e))
			if text, ok := e.(string); ok {
				parts[len(parts)-1] = text
			}
		}

		h.Set(name, strings.Join(parts, ","))

		return nil
	}

	text, err := scalarText(v, sh, memberFormat(r, sh, rfc822))
	if err != nil {
		return err
	}

	h.Set(name, text)

	return nil
}

// restBody writes the body: the payload member as it is when it is a blob or
// a string, the payload structure, or the members left over.
func (s *Service) restBody(call *inproc.Call, sh *model.Shape, body *pyjson.Object) error {
	if sh == nil {
		return nil
	}

	if sh.Payload != "" {
		v, ok := body.Get(sh.Payload)
		if !ok {
			return nil
		}

		m := sh.Lookup(sh.Payload)
		psh := s.Shape(m)

		switch psh.Type {
		case model.TypeBlob, model.TypeString:
			call.Body = blobBytes(v)

			return nil
		default:
			return s.restStructure(call, psh, serializedName(m), m.XMLNamespace, v)
		}
	}

	if body.Len() == 0 {
		return nil
	}

	root := sh.LocationName
	if root == "" {
		root = "Request"
	}

	return s.restStructure(call, sh, root, sh.XMLNamespace, body)
}

func (s *Service) restStructure(call *inproc.Call, sh *model.Shape, root, ns string, v any) error {
	if s.Metadata.Protocol == protoRestJSON {
		jv, err := s.jsonValue(v, sh, unixTimestamp)
		if err != nil {
			return err
		}

		call.ContentType = "application/json"
		call.Body = []byte(pyjson.Compact(jv))

		return nil
	}

	if sh.LocationName != "" {
		root = sh.LocationName
	}

	if ns == "" {
		ns = sh.XMLNamespace
	}

	var b strings.Builder

	b.WriteString("<" + root)

	if ns != "" {
		b.WriteString(` xmlns="` + ns + `"`)
	}

	b.WriteString(">")

	err := s.xmlMembers(&b, v, sh)
	if err != nil {
		return err
	}

	b.WriteString("</" + root + ">")
	call.Body = []byte(b.String())

	return nil
}

// xmlValue writes v under the element name, as botocore's rest-xml
// serializer does.
func (s *Service) xmlValue(b *strings.Builder, name string, v any, sh *model.Shape, r *model.Ref) error {
	switch sh.Type {
	case model.TypeStructure:
		b.WriteString("<" + name + ">")

		err := s.xmlMembers(b, v, sh)
		if err != nil {
			return err
		}

		b.WriteString("</" + name + ">")
	case model.TypeList:
		l, _ := v.([]any)

		return s.xmlList(b, name, l, sh, sh.Flattened || r.Flattened)
	case model.TypeMap:
		o, _ := v.(*pyjson.Object)

		return s.xmlMap(b, name, o, sh)
	default:
		text, err := scalarText(v, sh, memberFormat(r, sh, iso8601))
		if err != nil {
			return err
		}

		b.WriteString("<" + name + ">")
		_ = xml.EscapeText(b, []byte(text))
		b.WriteString("</" + name + ">")
	}

	return nil
}

// xmlList writes a list under name, its members each under its own element
// or, flattened, each under name.
//
//nolint:revive // flag-parameter: a flattened list has no element of its own.
func (s *Service) xmlList(b *strings.Builder, name string, l []any, sh *model.Shape, flattened bool) error {
	memberName := nameOr(sh.Member, "member")

	if flattened {
		memberName = name
	} else {
		b.WriteString("<" + name + ">")
	}

	for _, e := range l {
		err := s.xmlValue(b, memberName, e, s.Shape(sh.Member), sh.Member)
		if err != nil {
			return err
		}
	}

	if !flattened {
		b.WriteString("</" + name + ">")
	}

	return nil
}

// xmlMap writes a map under name, each entry an <entry> of its key and value.
func (s *Service) xmlMap(b *strings.Builder, name string, o *pyjson.Object, sh *model.Shape) error {
	b.WriteString("<" + name + ">")

	if o == nil {
		o = pyjson.NewObject()
	}

	for _, k := range o.Keys() {
		x, _ := o.Get(k)
		b.WriteString("<entry><" + nameOr(sh.Key, "key") + ">")
		_ = xml.EscapeText(b, []byte(k))
		b.WriteString("</" + nameOr(sh.Key, "key") + ">")

		err := s.xmlValue(b, nameOr(sh.Value, "value"), x, s.Shape(sh.Value), sh.Value)
		if err != nil {
			return err
		}

		b.WriteString("</entry>")
	}

	b.WriteString("</" + name + ">")

	return nil
}

func (s *Service) xmlMembers(b *strings.Builder, v any, sh *model.Shape) error {
	o, ok := v.(*pyjson.Object)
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

		err := s.xmlValue(b, serializedName(m), x, s.Shape(m), m)
		if err != nil {
			return err
		}
	}

	return nil
}
