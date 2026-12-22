// Package model is the part of a botocore service model a client needs at run
// time: the metadata, the operations and the shapes, without documentation or
// constraints. gostack-codegen writes each generated service's model in this
// form, as the Model constant of internal/api/<service>, from botocore's spec
// without LocalStack's patches, as a boto3 client reads it; Parse reads it
// back.
package model

import (
	"encoding/json"
	"fmt"
)

// Shape types, as botocore spells them.
const (
	TypeStructure = "structure"
	TypeList      = "list"
	TypeMap       = "map"
	TypeString    = "string"
	TypeInteger   = "integer"
	TypeLong      = "long"
	TypeFloat     = "float"
	TypeDouble    = "double"
	TypeBoolean   = "boolean"
	TypeTimestamp = "timestamp"
	TypeBlob      = "blob"
)

// Locations of a rest member, the values of its "location" trait. A member
// with none is in the body.
const (
	LocationHeader     = "header"
	LocationHeaders    = "headers"
	LocationQuery      = "querystring"
	LocationURI        = "uri"
	LocationStatusCode = "statusCode"
)

// Service is a service model.
type Service struct {
	Metadata   Metadata              `json:"metadata"`
	Operations map[string]*Operation `json:"operations"`
	Shapes     map[string]*Shape     `json:"shapes"`
}

// Metadata is the service's "metadata". Protocol is the one botocore speaks
// to it.
type Metadata struct {
	APIVersion      string `json:"apiVersion,omitempty"`
	Protocol        string `json:"protocol"`
	TargetPrefix    string `json:"targetPrefix,omitempty"`
	JSONVersion     string `json:"jsonVersion,omitempty"`
	SigningName     string `json:"signingName,omitempty"`
	EndpointPrefix  string `json:"endpointPrefix,omitempty"`
	ServiceID       string `json:"serviceId,omitempty"`
	XMLNamespace    string `json:"xmlNamespace,omitempty"`
	QueryCompatible bool   `json:"queryCompatible,omitempty"`
}

// Operation is one operation, with the method and request URI template of
// its "http" trait.
type Operation struct {
	Name       string `json:"name"`
	Method     string `json:"method,omitempty"`
	RequestURI string `json:"requestUri,omitempty"`
	Input      *Ref   `json:"input,omitempty"`
	Output     *Ref   `json:"output,omitempty"`
	// ChecksumMember is the input member that names the request checksum's
	// algorithm, from the "httpChecksum" trait; ChecksumRequired is that
	// trait's requestChecksumRequired.
	ChecksumMember   string `json:"checksumMember,omitempty"`
	ChecksumRequired bool   `json:"checksumRequired,omitempty"`
}

// Ref points at a shape and adds the traits of a member, input or output.
// Name is a member's name, empty for any other.
type Ref struct {
	Name            string `json:"name,omitempty"`
	Shape           string `json:"shape"`
	Location        string `json:"location,omitempty"`
	LocationName    string `json:"locationName,omitempty"`
	XMLNamespace    string `json:"xmlNamespace,omitempty"`
	XMLAttribute    bool   `json:"xmlAttribute,omitempty"`
	Flattened       bool   `json:"flattened,omitempty"`
	TimestampFormat string `json:"timestampFormat,omitempty"`
	JSONValue       bool   `json:"jsonvalue,omitempty"`
	ResultWrapper   string `json:"resultWrapper,omitempty"`
	Streaming       bool   `json:"streaming,omitempty"`
	HostLabel       bool   `json:"hostLabel,omitempty"`
	// IdempotencyToken marks a member a client fills with a new UUID when
	// it is not given.
	IdempotencyToken bool `json:"idempotencyToken,omitempty"`
}

// Shape is one shape. Members keep the order of the spec.
type Shape struct {
	Type            string `json:"type"`
	Members         []Ref  `json:"members,omitempty"`
	Member          *Ref   `json:"member,omitempty"`
	Key             *Ref   `json:"key,omitempty"`
	Value           *Ref   `json:"value,omitempty"`
	LocationName    string `json:"locationName,omitempty"`
	XMLNamespace    string `json:"xmlNamespace,omitempty"`
	Flattened       bool   `json:"flattened,omitempty"`
	TimestampFormat string `json:"timestampFormat,omitempty"`
	JSONValue       bool   `json:"jsonvalue,omitempty"`
	Payload         string `json:"payload,omitempty"`
	Streaming       bool   `json:"streaming,omitempty"`
	Document        bool   `json:"document,omitempty"`
	// EventStream marks a structure whose members are the events of an
	// event stream.
	EventStream bool `json:"eventstream,omitempty"`
	Exception   bool `json:"exception,omitempty"`
	// ErrorCode is the code of an exception's "error" trait, empty when the
	// code is the shape's name.
	ErrorCode string `json:"errorCode,omitempty"`
}

// Lookup is the member called name, nil when there is none.
func (s *Shape) Lookup(name string) *Ref {
	for i := range s.Members {
		if s.Members[i].Name == name {
			return &s.Members[i]
		}
	}

	return nil
}

// Parse reads a model written by gostack-codegen.
func Parse(data string) (*Service, error) {
	var s Service

	err := json.Unmarshal([]byte(data), &s)
	if err != nil {
		return nil, fmt.Errorf("parse model: %w", err)
	}

	return &s, nil
}

// Shape is the shape r points at, nil when the model has none of that name.
func (s *Service) Shape(r *Ref) *Shape {
	if r == nil {
		return nil
	}

	return s.Shapes[r.Shape]
}
