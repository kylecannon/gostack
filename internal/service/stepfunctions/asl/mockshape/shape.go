// Package mockshape holds the output shapes of the API calls of the service
// integrations, which TestState checks a mocked result against. shapes_gen.go
// is generated from the botocore models: make gen.
package mockshape

// Shape is a shape of an API's model: its kind (structure, list, map, string,
// timestamp, integer, long, float, double, boolean, blob or document), and
// what the kind refers to, as keys of Shapes.
type Shape struct {
	Kind     string
	Members  map[string]string
	Required []string
	Member   string
	Value    string
	Enum     []string
}
