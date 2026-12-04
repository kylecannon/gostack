package ses_test

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/kylecannon/gostack/api/openapi"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

const (
	localstackSpecPath = "../../../specs/localstack/openapi.yaml"
	specResource       = "openapi.json"
)

// openAPI is an OpenAPI 3.1 document whose JSON response schemas can validate a
// body.
type openAPI struct {
	compiler *jsonschema.Compiler
}

func loadOpenAPI(t *testing.T, data []byte) *openAPI {
	t.Helper()

	var document any
	require.NoError(t, yaml.Unmarshal(data, &document))

	asJSON, err := json.Marshal(document)
	require.NoError(t, err)

	parsed, err := jsonschema.UnmarshalJSON(bytes.NewReader(asJSON))
	require.NoError(t, err)

	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource(specResource, parsed))

	return &openAPI{compiler: compiler}
}

// valid checks body against the JSON schema of the 200 of GET path.
func (o *openAPI) valid(t *testing.T, path, body string) {
	t.Helper()

	pointer := specResource + "#/paths/" + url.PathEscape(strings.ReplaceAll(path, "/", "~1")) +
		"/get/responses/200/content/application~1json/schema"

	schema, err := o.compiler.Compile(pointer)
	require.NoError(t, err, "no schema at %s", pointer)

	instance, err := jsonschema.UnmarshalJSON(strings.NewReader(body))
	require.NoError(t, err, body)
	require.NoError(t, schema.Validate(instance), body)
}

// The mailbox answers in the shape of LocalStack's openapi.yaml at /_aws/ses
// and in the shape api/openapi/gostack.yaml documents at the canonical path,
// for each kind of send.
func Test_DeveloperAPI_matchesSpecs(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile(localstackSpecPath)
	require.NoError(t, err)

	localstack := loadOpenAPI(t, data)
	gostack := loadOpenAPI(t, openapi.Spec)

	s := newStack(t)
	// LocalStack's schema has no null for Subject and html_part, though its
	// code writes null when a send has none, so the listing it is checked
	// against has both.
	s.sendEmail("Message.Body.Html.Data", "<b>x</b>")
	s.sesOK("CreateTemplate", "Template.TemplateName", "t", "Template.SubjectPart", "s")
	s.sesOK("SendTemplatedEmail", "Source", sender, "Destination.ToAddresses.member.1", recipient,
		"Template", "t", "TemplateData", "{}")
	s.sesOK("SendRawEmail", "RawMessage.Data", b64("From: "+sender+"\n\nbody"))

	_, body := s.mail("/_aws/ses")
	require.Equal(t, 3, strings.Count(body, `"Id":`), body)
	localstack.valid(t, "/_aws/ses", body)

	s.sendEmail()

	_, body = s.mail("/_gostack/services/ses/messages")
	require.Contains(t, body, `"html_part":null`)
	gostack.valid(t, "/_gostack/services/ses/messages", body)

	// The other two paths the routes answer at, each documented.
	_, body = s.mail("/_gostack/services/ses")
	gostack.valid(t, "/_gostack/services/ses", body)

	// LocalStack serves no /_aws/ses/messages; gostack.yaml names it as an alias
	// of the canonical listing.
	_, body = s.mail("/_aws/ses/messages")
	gostack.valid(t, "/_gostack/services/ses/messages", body)
}
