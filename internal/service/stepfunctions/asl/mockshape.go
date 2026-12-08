package asl

import (
	"slices"
	"strings"

	"github.com/kylecannon/gostack/internal/service/stepfunctions/asl/mockshape"
)

// Field validation modes of a mock.
const (
	MockStrict  = "STRICT"
	MockPresent = "PRESENT"
	MockNone    = "NONE"
)

// mockServiceNames are the botocore names of the services an ARN names
// differently.
var mockServiceNames = map[string]string{"states": "stepfunctions", "sfn": "stepfunctions"}

// MockResultProblem checks a mocked result of the Task state st against the
// output shape of the API its integration calls, as LocalStack does, and
// returns what is wrong with it, "" when nothing is or when the state's
// integration has no shape here. A STRICT mode also requires the members the
// shape requires; NONE checks nothing.
func (st *State) MockResultProblem(v any, mode string) string {
	if mode == MockNone || st.Type != typeTask {
		return ""
	}

	service, action, ok := integrationCall(st.Resource)
	if !ok {
		return ""
	}

	root, ok := mockshape.Operations[service+":"+strings.ToLower(action)]
	if !ok {
		return ""
	}

	return (&mockChecker{strict: mode == MockStrict}).check(v, root, "")
}

// integrationCall is the botocore service and the action of a service
// integration's resource, arn:aws:states:::<service>:<action> or
// arn:aws:states:::aws-sdk:<service>:<action>.
func integrationCall(arn string) (service, action string, ok bool) {
	parts := strings.Split(arn, ":")
	if len(parts) < integrationMinParts || parts[0] != arnWord || parts[2] != statesService ||
		parts[3] != "" || parts[4] != "" {
		return "", "", false
	}

	rest := parts[5:]
	if rest[0] == "aws-sdk" {
		rest = rest[1:]
	}

	if len(rest) < integrationRest {
		return "", "", false
	}

	service = strings.ToLower(rest[0])
	if n, ok := mockServiceNames[service]; ok {
		service = n
	}

	action, _, _ = strings.Cut(strings.Join(rest[1:], ":"), ".")

	return service, action, true
}

// integrationMinParts is the fewest ":" parts of a service integration ARN.
const (
	integrationMinParts = 7
	integrationRest     = 2
)

// arnWord starts every ARN.
const arnWord = "arn"

const mockProblemPrefix = "Mock result schema validation error: "

// mockChecker checks a mocked result against shapes.
type mockChecker struct {
	strict bool
}

// check checks v against the shape named key; field names the member v is of,
// "" at the root.
func (c *mockChecker) check(v any, key, field string) string {
	sh := mockshape.Shapes[key]
	if sh == nil {
		return ""
	}

	wrong := func(what string) string { return mockProblemPrefix + "Field '" + field + "' must be " + what }

	switch sh.Kind {
	case "structure":
		return c.structure(v, sh)
	case "list":
		list, ok := v.([]any)
		if !ok {
			return wrong("an array")
		}

		return c.each(list, sh.Member, field)
	case "map":
		o, ok := v.(*Object)
		if !ok {
			return wrong("an object")
		}

		items := make([]any, 0, o.Len())

		for _, k := range o.Keys() {
			item, _ := o.Get(k)
			items = append(items, item)
		}

		return c.each(items, sh.Value, field)
	default:
		return scalarProblem(v, sh, field)
	}
}

// scalarProblem checks v against a shape of a plain value.
func scalarProblem(v any, sh *mockshape.Shape, field string) string {
	wrong := func(what string) string { return mockProblemPrefix + "Field '" + field + "' must be " + what }

	switch sh.Kind {
	case "string", "timestamp", "blob":
		s, ok := v.(string)
		if !ok {
			return wrong("a string")
		}

		if len(sh.Enum) > 0 && !slices.Contains(sh.Enum, s) {
			return mockProblemPrefix + "Field '" + field + "' is not an expected value"
		}
	case "integer", "long":
		if _, isInt := v.(int64); !isInt {
			return wrong("a number")
		}
	case "float", "double":
		switch v.(type) {
		case int64, float64, bool:
		default:
			return wrong("a number")
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return wrong("a boolean")
		}
	default:
	}

	return ""
}

func (c *mockChecker) each(items []any, key, field string) string {
	for _, item := range items {
		if p := c.check(item, key, field); p != "" {
			return p
		}
	}

	return ""
}

func (c *mockChecker) structure(v any, sh *mockshape.Shape) string {
	o, ok := v.(*Object)
	if !ok {
		return "Mock result must be a valid JSON object, but got '" + pyTypeName(v) + "' instead"
	}

	byName := map[string]string{}
	for name, ref := range sh.Members {
		byName[SFNCased(name)] = ref
	}

	if c.strict {
		for _, r := range sh.Required {
			if _, present := o.Get(SFNCased(r)); !present {
				return mockProblemPrefix + "Required field '" + SFNCased(r) + "' is missing"
			}
		}
	}

	for _, k := range o.Keys() {
		ref, known := byName[k]
		if !known {
			continue
		}

		item, _ := o.Get(k)
		if p := c.check(item, ref, k); p != "" {
			return p
		}
	}

	return ""
}
