package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"

	"github.com/kylecannon/gostack/codegen/spec"
	"github.com/kylecannon/gostack/internal/protocol/model"
)

// clientProtocols are the protocols botocore speaks, most preferred first
// (botocore.client's PRIORITY_ORDERED_SUPPORTED_PROTOCOLS, cut to the ones
// gostack serves).
var clientProtocols = []string{protoJSON, protoRestJSON, protoRestXML, protoQuery}

// modelFile is model.go: the Model constant, the service's botocore model in
// the form internal/protocol/model reads, for a client in the same process.
func (g *generator) modelFile(client *spec.Service) (string, error) {
	m := clientModel(client)

	data, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("encode the model: %w", err)
	}

	var p printer

	p.f("// Model is the %s botocore model a client reads with internal/protocol/model:", g.name)
	p.f("// metadata, operations and shapes, without documentation or constraints.")
	// A raw string on one line keeps the model readable; json.Marshal escapes
	// every newline, and a backquote, which a raw string cannot hold, falls
	// back to a quoted one.
	lit := "`" + string(data) + "`"
	if bytes.ContainsRune(data, '`') {
		lit = strconv.Quote(string(data))
	}

	p.f("const Model = %s", lit)

	return p.buf.String(), nil
}

// clientModel is svc in the form internal/protocol/model reads.
func clientModel(svc *spec.Service) *model.Service {
	md := svc.Metadata
	out := &model.Service{
		Metadata: model.Metadata{
			APIVersion: md.APIVersion, Protocol: clientProtocol(svc), TargetPrefix: md.TargetPrefix,
			JSONVersion: md.JSONVersion, SigningName: md.SigningName, EndpointPrefix: md.EndpointPrefix,
			ServiceID: md.ServiceID, XMLNamespace: md.XMLNamespace, QueryCompatible: md.IsQueryCompatible(),
		},
		Operations: make(map[string]*model.Operation, len(svc.Operations)),
		Shapes:     make(map[string]*model.Shape, len(svc.Shapes)),
	}

	for name, op := range svc.Operations {
		o := &model.Operation{Name: op.Name, Input: clientRef(op.Input), Output: clientRef(op.Output)}
		if op.HTTP != nil {
			o.Method, o.RequestURI = op.HTTP.Method, op.HTTP.RequestURI
		}

		if op.HTTPChecksum != nil {
			o.ChecksumMember = op.HTTPChecksum.RequestAlgorithmMember
			o.ChecksumRequired = op.HTTPChecksum.RequestChecksumRequired
		}

		out.Operations[name] = o
	}

	for name, s := range svc.Shapes {
		out.Shapes[name] = clientShape(s)
	}

	return out
}

func clientProtocol(svc *spec.Service) string {
	declared := declaredProtocols(svc)

	for _, p := range clientProtocols {
		if slices.Contains(declared, p) {
			return p
		}
	}

	return svc.Metadata.Protocol
}

func clientShape(s *spec.Shape) *model.Shape {
	out := &model.Shape{
		Type: s.Type, Member: clientRef(s.Member), Key: clientRef(s.Key), Value: clientRef(s.Value),
		LocationName: s.LocationName, XMLNamespace: namespaceURI(s.XMLNamespace), Flattened: s.Flattened,
		TimestampFormat: s.TimestampFormat, JSONValue: s.JSONValue, Payload: s.Payload, Streaming: s.Streaming,
		Document: s.Document, EventStream: s.EventStream, Exception: s.Exception,
	}

	if s.Error != nil {
		out.ErrorCode = s.Error.Code
	}

	for _, m := range s.Members {
		r := clientRef(&m.Ref)
		r.Name = m.Name
		out.Members = append(out.Members, *r)
	}

	return out
}

func clientRef(r *spec.Ref) *model.Ref {
	if r == nil {
		return nil
	}

	return &model.Ref{
		Shape: r.Shape, Location: r.Location, LocationName: r.LocationName, XMLNamespace: namespaceURI(r.XMLNamespace),
		XMLAttribute: r.XMLAttribute, Flattened: r.Flattened, TimestampFormat: r.TimestampFormat,
		JSONValue: r.JSONValue, ResultWrapper: r.ResultWrapper, Streaming: r.Streaming, HostLabel: r.HostLabel,
		IdempotencyToken: r.IdempotencyToken,
	}
}

func namespaceURI(n *spec.XMLNamespace) string {
	if n == nil {
		return ""
	}

	return n.URI
}
