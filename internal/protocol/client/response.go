package client

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/kylecannon/gostack/internal/inproc"
	"github.com/kylecannon/gostack/internal/protocol/model"
	"github.com/kylecannon/gostack/internal/pyjson"
)

// Response is the answer of a successful call of op as botocore parses it,
// with each value as LocalStack's to_json_str writes it: a timestamp as
// Python's isoformat, a blob as Python's repr of its bytes, and a streamed
// body as its text. Members keep botocore's names; Cased renames them.
func (s *Service) Response(op *model.Operation, resp inproc.Response) (any, error) {
	sh := s.Shape(op.Output)
	if sh == nil {
		return pyjson.NewObject(), nil
	}

	err := s.eventStream(op)
	if err != nil {
		return nil, err
	}

	switch s.Metadata.Protocol {
	case protoJSON:
		return s.jsonBody(resp.Body, sh)
	case protoQuery:
		return s.queryBody(resp.Body, op.Output.ResultWrapper, sh)
	case protoRestJSON, protoRestXML:
		return s.restResponse(resp, sh)
	default:
		return nil, errors.New("the " + s.Metadata.Protocol + " protocol of " + s.name + " is not supported")
	}
}

func (s *Service) jsonBody(body []byte, sh *model.Shape) (any, error) {
	if len(bytes.TrimSpace(body)) == 0 {
		return pyjson.NewObject(), nil
	}

	v, err := pyjson.Parse(string(body))
	if err != nil {
		return nil, err //nolint:wrapcheck // the error is the cause as it is.
	}

	return s.fromJSON(v, sh), nil
}

// fromJSON is v as botocore's JSON parser reads it for sh: a structure keeps
// the members of its shape, in the shape's order, without the null ones.
func (s *Service) fromJSON(v any, sh *model.Shape) any {
	if sh == nil || v == nil || sh.Document || sh.JSONValue {
		return v
	}

	switch sh.Type {
	case model.TypeStructure:
		o, ok := v.(*pyjson.Object)
		if !ok {
			return v
		}

		return s.fromJSONStructure(o, sh)
	case model.TypeList:
		l, ok := v.([]any)
		if !ok {
			return v
		}

		out := make([]any, len(l))
		for i, e := range l {
			out[i] = s.fromJSON(e, s.Shape(sh.Member))
		}

		return out
	case model.TypeMap:
		o, ok := v.(*pyjson.Object)
		if !ok {
			return v
		}

		out := pyjson.NewObject()

		for _, k := range o.Keys() {
			x, _ := o.Get(k)
			out.Set(k, s.fromJSON(x, s.Shape(sh.Value)))
		}

		return out
	case model.TypeTimestamp:
		t, err := timestampOf(v)
		if err != nil {
			return v
		}

		return t
	case model.TypeBlob:
		text, _ := v.(string)

		raw, err := base64.StdEncoding.DecodeString(text)
		if err != nil {
			return v
		}

		return raw
	default:
		return v
	}
}

// fromJSONStructure is o's members that sh has, in sh's order, without the
// null ones and those a rest protocol binds elsewhere.
func (s *Service) fromJSONStructure(o *pyjson.Object, sh *model.Shape) *pyjson.Object {
	out := pyjson.NewObject()

	for i := range sh.Members {
		m := &sh.Members[i]
		if m.Location != "" {
			continue
		}

		x, ok := o.Get(serializedName(m))
		if !ok || x == nil {
			continue
		}

		out.Set(m.Name, s.fromJSON(x, s.Shape(m)))
	}

	return out
}

// node is an XML element: its local name, its text and its children.
type node struct {
	name     string
	text     string
	children []*node
}

func parseXML(body []byte) (*node, error) {
	dec := xml.NewDecoder(bytes.NewReader(body))

	var stack []*node

	var root *node

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, err //nolint:wrapcheck // the error is the cause as it is.
		}

		switch t := tok.(type) {
		case xml.StartElement:
			n := &node{name: t.Name.Local}
			if len(stack) > 0 {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, n)
			} else if root == nil {
				root = n
			}

			stack = append(stack, n)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text += string(t)
			}
		default:
		}
	}

	if root == nil {
		return nil, errors.New("no XML element in the answer")
	}

	return root, nil
}

// byName groups n's children by name.
func (n *node) byName() map[string][]*node {
	out := make(map[string][]*node, len(n.children))
	for _, c := range n.children {
		out[c.name] = append(out[c.name], c)
	}

	return out
}

func (s *Service) queryBody(body []byte, wrapper string, sh *model.Shape) (any, error) {
	root, err := parseXML(body)
	if err != nil {
		return nil, err
	}

	if wrapper != "" {
		found := root.byName()[wrapper]
		if len(found) == 0 {
			return pyjson.NewObject(), nil
		}

		root = found[0]
	}

	return s.fromXMLStructure(root, sh), nil
}

// fromXMLStructure reads a structure from n as botocore's XML parsers do,
// leaving out the members a rest protocol binds elsewhere.
func (s *Service) fromXMLStructure(n *node, sh *model.Shape) *pyjson.Object {
	out := pyjson.NewObject()
	children := n.byName()

	for i := range sh.Members {
		m := &sh.Members[i]
		if m.Location != "" {
			continue
		}

		msh := s.Shape(m)
		if msh == nil {
			continue
		}

		found := children[xmlKey(m, msh)]
		if len(found) == 0 {
			continue
		}

		out.Set(m.Name, s.fromXML(found, msh, m))
	}

	return out
}

// xmlKey is the element name of a member (botocore's _member_key_name).
func xmlKey(m *model.Ref, sh *model.Shape) string {
	if sh.Type == model.TypeList && (sh.Flattened || m.Flattened) && sh.Member != nil && sh.Member.LocationName != "" {
		return sh.Member.LocationName
	}

	return serializedName(m)
}

// fromXML reads the elements found for one member.
func (s *Service) fromXML(found []*node, sh *model.Shape, r *model.Ref) any {
	switch sh.Type {
	case model.TypeStructure:
		return s.fromXMLStructure(found[0], sh)
	case model.TypeList:
		items := found
		if !sh.Flattened && !r.Flattened {
			items = found[0].children
		}

		out := make([]any, 0, len(items))
		for _, it := range items {
			out = append(out, s.fromXML([]*node{it}, s.Shape(sh.Member), sh.Member))
		}

		return out
	case model.TypeMap:
		entries := found
		if !sh.Flattened && !r.Flattened {
			entries = found[0].children
		}

		out := pyjson.NewObject()
		keyName, valueName := nameOr(sh.Key, "key"), nameOr(sh.Value, "value")

		for _, e := range entries {
			var k string

			var v any

			for _, pair := range e.children {
				switch pair.name {
				case keyName:
					k = pair.text
				case valueName:
					v = s.fromXML([]*node{pair}, s.Shape(sh.Value), sh.Value)
				default:
				}
			}

			out.Set(k, v)
		}

		return out
	default:
		return scalarFromText(found[0].text, sh)
	}
}

// scalarFromText reads a scalar's text.
func scalarFromText(text string, sh *model.Shape) any {
	switch sh.Type {
	case model.TypeInteger, model.TypeLong:
		n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
		if err == nil {
			return n
		}
	case model.TypeFloat, model.TypeDouble:
		f, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
		if err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) {
			return f
		}
	case model.TypeBoolean:
		return text == "true"
	case model.TypeTimestamp:
		t, err := timestampOf(text)
		if err == nil {
			return t
		}
	case model.TypeBlob:
		raw, err := base64.StdEncoding.DecodeString(text)
		if err == nil {
			return raw
		}
	default:
	}

	return text
}

// restResponse reads a rest answer: the header, headers and status code
// members, then the payload member or the body's members.
func (s *Service) restResponse(resp inproc.Response, sh *model.Shape) (any, error) {
	out := s.restBound(resp, sh)

	if sh.Payload != "" {
		return s.restPayload(resp, sh, out)
	}

	if len(bytes.TrimSpace(resp.Body)) == 0 {
		return out, nil
	}

	v, err := s.restStructureBody(resp.Body, sh)
	if err != nil {
		return nil, err
	}

	if o, ok := v.(*pyjson.Object); ok {
		for _, k := range o.Keys() {
			x, _ := o.Get(k)
			out.Set(k, x)
		}
	}

	return out, nil
}

// restBound is the members of an answer bound to its head: header, headers
// and status code members.
func (s *Service) restBound(resp inproc.Response, sh *model.Shape) *pyjson.Object {
	out := pyjson.NewObject()

	for i := range sh.Members {
		m := &sh.Members[i]
		msh := s.Shape(m)

		switch m.Location {
		case model.LocationHeader:
			v := resp.Header.Values(m.LocationName)
			if len(v) == 0 {
				continue
			}

			out.Set(m.Name, headerValue(strings.Join(v, ","), m, msh))
		case model.LocationHeaders:
			prefix := strings.ToLower(m.LocationName)
			meta := pyjson.NewObject()

			for name, v := range resp.Header {
				lower := strings.ToLower(name)
				if strings.HasPrefix(lower, prefix) {
					meta.Set(lower[len(prefix):], strings.Join(v, ","))
				}
			}

			out.Set(m.Name, meta)
		case model.LocationStatusCode:
			out.Set(m.Name, int64(resp.Status))
		default:
		}
	}

	return out
}

// restPayload adds the payload member of an answer to out: a streamed or
// string body as its text, a blob as Python's repr of its bytes, a structure
// as it parses.
func (s *Service) restPayload(resp inproc.Response, sh *model.Shape, out *pyjson.Object) (any, error) {
	m := sh.Lookup(sh.Payload)
	psh := s.Shape(m)

	switch {
	case psh.Type == model.TypeBlob && (psh.Streaming || m.Streaming), psh.Type == model.TypeString:
		out.Set(m.Name, string(resp.Body))
	case psh.Type == model.TypeBlob:
		out.Set(m.Name, resp.Body)
	case len(bytes.TrimSpace(resp.Body)) > 0:
		v, err := s.restStructureBody(resp.Body, psh)
		if err != nil {
			return nil, err
		}

		out.Set(m.Name, v)
	default:
	}

	return out, nil
}

func (s *Service) restStructureBody(body []byte, sh *model.Shape) (any, error) {
	if s.Metadata.Protocol == protoRestJSON {
		return s.jsonBody(body, sh)
	}

	root, err := parseXML(body)
	if err != nil {
		return nil, err
	}

	return s.fromXMLStructure(root, sh), nil
}

// headerValue reads a header member.
func headerValue(text string, r *model.Ref, sh *model.Shape) any {
	if r.JSONValue || sh.JSONValue {
		raw, err := base64.StdEncoding.DecodeString(text)
		if err == nil {
			v, err := pyjson.Parse(string(raw))
			if err == nil {
				return v
			}
		}

		return text
	}

	if sh.Type == model.TypeList {
		parts := strings.Split(text, ",")
		out := make([]any, len(parts))

		for i, p := range parts {
			out[i] = strings.TrimSpace(p)
		}

		return out
	}

	if sh.Type == model.TypeTimestamp {
		t, err := time.Parse(http.TimeFormat, text)
		if err == nil {
			return t
		}
	}

	return scalarFromText(text, sh)
}
