package lambda

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	lambdaapi "github.com/kylecannon/gostack/internal/api/lambda"
	"github.com/kylecannon/gostack/internal/protocol"
	"github.com/kylecannon/gostack/internal/request"
)

// allRuntimes is LocalStack's ALL_RUNTIMES: the runtimes a Zip function may
// name, the deprecated ones among them, since LAMBDA_RUNTIME_VALIDATION is off.
var allRuntimes = map[string]bool{
	"nodejs24.x": true, "nodejs22.x": true, "nodejs20.x": true, "nodejs18.x": true, "nodejs16.x": true,
	"nodejs14.x": true, "nodejs12.x": true,
	"python3.14": true, "python3.13": true, "python3.12": true, "python3.11": true, "python3.10": true,
	"python3.9": true, "python3.8": true, "python3.7": true,
	"java25": true, "java21": true, "java17": true, "java11": true, "java8.al2": true, "java8": true,
	"dotnet10": true, "dotnet8": true, "dotnet6": true, "dotnetcore3.1": true,
	"go1.x":   true,
	"ruby3.4": true, "ruby3.3": true, "ruby3.2": true, "ruby2.7": true,
	"provided.al2023": true, "provided.al2": true, "provided": true,
}

// validRuntimes is LocalStack's VALID_RUNTIMES, as its error message prints it.
const validRuntimes = "[nodejs20.x, python3.14, provided.al2023, python3.12, python3.13, nodejs24.x, " +
	"nodejs22.x, java25, python3.10, python3.11, java21, ruby3.3, ruby3.4, ruby3.2, python3.8, python3.9, " +
	"java17, nodejs16.x, dotnet10, dotnet8, java11, dotnet6, nodejs18.x, provided.al2, java8.al2]"

// snapStartRuntimes are the runtimes SnapStart may be turned on for.
var snapStartRuntimes = map[string]bool{
	"java11": true, "java17": true, "java21": true, "java25": true,
	"python3.12": true, "python3.13": true, "dotnet8": true, "dotnet10": true,
}

// none is how Python prints a missing value in an error message, and the
// SnapStart ApplyOn that turns SnapStart off.
const none = "None"

// pyNone is how Python prints a missing value in an error message.
func pyNone(s *string) string {
	if s == nil {
		return none
	}

	return *s
}

// checkRuntime refuses a runtime a Zip function may not name.
func checkRuntime(runtime *string) error {
	if runtime != nil && allRuntimes[*runtime] {
		return nil
	}

	return invalidParameter("Value " + pyNone(runtime) + " at 'runtime' failed to satisfy constraint: " +
		"Member must satisfy enum value set: " + validRuntimes + " or be a valid ARN")
}

// checkRole refuses a role that is not an IAM role ARN.
func checkRole(role *string) error {
	if role != nil && isRole(*role) {
		return nil
	}

	return validation("1 validation error detected: Value '" + pyNone(role) + "' at 'role' failed to satisfy " +
		"constraint: Member must satisfy regular expression pattern: " + rolePattern)
}

// checkArchitectures refuses anything but one of x86_64 and arm64. An empty
// list is no list.
func checkArchitectures(architectures []string) error {
	if len(architectures) == 0 {
		return nil
	}

	value := "1 validation error detected: Value '[" + strings.Join(architectures, ", ") +
		"]' at 'architectures' failed to "

	if len(architectures) != 1 {
		return validation(value + "satisfy constraint: Member must have length less than or equal to 1")
	}

	if architectures[0] != "x86_64" && architectures[0] != "arm64" {
		return validation(value + "satisfy constraint: Member must satisfy constraint: [Member must satisfy enum " +
			"value set: [x86_64, arm64], Member must not be null]")
	}

	return nil
}

// envLimit is LAMBDA_LIMITS_MAX_FUNCTION_ENVVAR_SIZE_BYTES.
const envLimit = 4 * 1024

// checkEnvironment refuses variables whose json, as Python's json.dumps with
// compact separators writes it, is over 4KB. The message prints the variables
// in the order the request body has them.
func checkEnvironment(ctx context.Context, env map[string]string) error {
	if len(env) == 0 || len(pyCompactJSON(env, slices.Sorted(maps.Keys(env)))) <= envLimit {
		return nil
	}

	measured := pyCompactJSON(env, envOrder(bodyOf(ctx), env))

	return invalidParameter("Lambda was unable to configure your environment variables because the environment " +
		"variables you have provided exceeded the 4KB limit. String measured: " + measured)
}

// bodyKey is the context key of the request body serve keeps for
// checkEnvironment.
type bodyKey struct{}

// bodyOf is the request body serve kept in ctx, nil when it kept none.
func bodyOf(ctx context.Context) []byte {
	body, _ := ctx.Value(bodyKey{}).([]byte)

	return body
}

// keepBody reads the body of rc's request and keeps it in the request's
// context, for an operation whose error message needs the order of the keys
// of a json object. The generated decoder reads the same bytes after it,
// without reading them again.
func keepBody(rc *request.Context) {
	r := rc.Request

	body, err := protocol.ReadRequest(r)
	protocol.PutBack(r, body, err)

	if err == nil {
		rc.Request = r.WithContext(context.WithValue(r.Context(), bodyKey{}, body))
	}
}

// pyCompactJSON writes env as json.dumps(env, separators=(",", ":")) does:
// keys in order, non-ASCII escaped as \uXXXX.
func pyCompactJSON(env map[string]string, order []string) string {
	var b strings.Builder

	b.WriteByte('{')

	for i, k := range order {
		if i > 0 {
			b.WriteByte(',')
		}

		b.WriteString(pyQuote(k))
		b.WriteByte(':')
		b.WriteString(pyQuote(env[k]))
	}

	b.WriteByte('}')

	return b.String()
}

// pyQuote is a json string as Python's json module writes it with
// ensure_ascii.
func pyQuote(s string) string {
	var b strings.Builder

	b.WriteByte('"')

	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r < 0x20 || r >= 0x7f:
			for _, u := range utf16.Encode([]rune{r}) {
				fmt.Fprintf(&b, `\u%04x`, u)
			}
		default:
			b.WriteRune(r)
		}
	}

	b.WriteByte('"')

	return b.String()
}

// envOrder is the order of the keys of the Environment.Variables object in a
// request body: the order Python's dict keeps them in. Keys it cannot find are
// put after, in sorted order.
func envOrder(body []byte, env map[string]string) []string {
	order := bodyEnvOrder(body, env)
	if len(order) == len(env) {
		return order
	}

	seen := map[string]bool{}
	for _, k := range order {
		seen[k] = true
	}

	rest := []string{}

	for k := range env {
		if !seen[k] {
			rest = append(rest, k)
		}
	}

	slices.Sort(rest)

	return append(order, rest...)
}

// envProbe is the Environment member of a request body, its variables unread.
type envProbe struct {
	Variables jsontext.Value `json:"Variables"`
}

// bodyEnvOrder is the keys of Environment.Variables in the order body has
// them, each once.
func bodyEnvOrder(body []byte, env map[string]string) []string {
	var probe struct {
		Environment envProbe `json:"Environment"`
	}

	if json.Unmarshal(body, &probe) != nil || len(probe.Environment.Variables) == 0 {
		return nil
	}

	dec := jsontext.NewDecoder(bytes.NewReader(probe.Environment.Variables))

	tok, err := dec.ReadToken()
	if err != nil || tok.Kind() != '{' {
		return nil
	}

	var order []string

	seen := map[string]bool{}

	for dec.PeekKind() == '"' {
		tok, err := dec.ReadToken()
		if err != nil {
			break
		}

		if k := tok.String(); !seen[k] {
			if _, ok := env[k]; ok {
				seen[k] = true
				order = append(order, k)
			}
		}

		if dec.SkipValue() != nil {
			break
		}
	}

	return order
}

// layerVersionARN is LocalStack's LAYER_VERSION_ARN_PATTERN.
var layerVersionARN = regexp.MustCompile(`^arn:aws[a-zA-Z-]*:lambda:[^:]+:\d{12}:layer:[^:]+(?::(\d+))?$`)

// checkLayers refuses layers: gostack keeps none, so every one LocalStack
// would look up does not exist.
func checkLayers(layers []string) error {
	if len(layers) > layerLimit {
		return invalidParameter("Cannot reference more than 5 layers.")
	}

	if len(layers) == 0 {
		return nil
	}

	// No layer exists, so the first one is reported.
	arn := layers[0]

	if m := layerVersionARN.FindStringSubmatch(arn); m == nil || m[1] == "" {
		return validation("1 validation error detected: Value '[" + arn + "]' at 'layers' failed to satisfy " +
			"constraint: Member must satisfy constraint: [Member must have length less than or equal to 2048, " +
			"Member must have length greater than or equal to 1, Member must satisfy regular expression pattern: " +
			`(arn:(aws[a-zA-Z-]*)?:lambda:(eusc-)?[a-z]{2}((-gov)|(-iso([a-z]?)))?-[a-z]+-\d{1}:\d{12}:layer:` +
			`[a-zA-Z0-9-_]+:[0-9]+)|(arn:[a-zA-Z0-9-]+:lambda:::awslayer:[a-zA-Z0-9-_]+), Member must not be null]`)
	}

	return invalidParameter("Layer version " + arn + " does not exist.")
}

// layerLimit is how many layers a function may name.
const layerLimit = 5

// checkSnapStart refuses an ApplyOn outside the enum, and SnapStart on a
// runtime that has none.
func checkSnapStart(s *lambdaapi.SnapStart, runtime string) error {
	applyOn := pyNone(s.ApplyOn)
	if applyOn != "PublishedVersions" && applyOn != none {
		return validation("1 validation error detected: Value '" + applyOn + "' at 'snapStart.applyOn' failed to " +
			"satisfy constraint: Member must satisfy enum value set: [PublishedVersions, None]")
	}

	if !snapStartRuntimes[runtime] {
		r := runtime
		if r == "" {
			r = none
		}

		return invalidParameter(r + " is not supported for SnapStart enabled functions.")
	}

	return nil
}

// checkPublishTo refuses a PublishTo other than LATEST_PUBLISHED.
func checkPublishTo(publishTo *string) error {
	if publishTo == nil || *publishTo == "LATEST_PUBLISHED" {
		return nil
	}

	return validation("1 validation error detected: Value '" + *publishTo + "' at 'publishTo' failed to satisfy " +
		"constraint: Member must satisfy enum value set: [LATEST_PUBLISHED]")
}

// maxListItems is the bounds of the model's MaxListItems, the MaxItems of
// every list operation.
const (
	minListItems = 1
	maxListItems = 10000
)

// maxItemsFailure is the failed check of a MaxItems outside MaxListItems, as
// AWS words a member constraint, or "" when it holds or is not set.
func maxItemsFailure(maxItems *int32) string {
	if maxItems == nil {
		return ""
	}

	value := "Value '" + strconv.Itoa(int(*maxItems)) + "' at 'maxItems' failed to satisfy constraint: "

	switch {
	case *maxItems < minListItems:
		return value + "Member must have value greater than or equal to " + strconv.Itoa(minListItems)
	case *maxItems > maxListItems:
		return value + "Member must have value less than or equal to " + strconv.Itoa(maxListItems)
	default:
		return ""
	}
}

// checkMaxItems refuses a MaxItems outside MaxListItems.
func checkMaxItems(maxItems *int32) error {
	if f := maxItemsFailure(maxItems); f != "" {
		return validation(validationMessage([]string{f}))
	}

	return nil
}
