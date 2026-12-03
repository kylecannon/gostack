package main

import (
	"context"
	"encoding/json"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

// serviceSSM is the service name the corpus, the rules and the known file use.
const serviceSSM = "ssm"

// Operation names the cases and rules name more than once.
const (
	opPutParameter    = "PutParameter"
	opGetParameter    = "GetParameter"
	opDeleteParameter = "DeleteParameter"
	opCreateWindow    = "CreateMaintenanceWindow"
)

// SSM reads a /aws/reference/secretsmanager/ parameter from Secrets Manager.
var _ = register(&harnessService{
	name:    serviceSSM,
	corpus:  ssmCorpus,
	rules:   ssmRules,
	needs:   []string{serviceSecrets},
	warm:    warmSSM,
	client:  func(cfg aws.Config) any { return ssm.NewFromConfig(cfg) },
	options: reflect.TypeFor[ssm.Options](),
})

// ssm is the side's SSM client.
func (sd *side) ssm() *ssm.Client {
	c, _ := sd.clients[serviceSSM].(*ssm.Client)

	return c
}

// warmSSM is SSM's warm-up call, DescribeParameters.
func warmSSM(ctx context.Context, sd *side) error {
	_, err := sd.ssm().DescribeParameters(ctx, &ssm.DescribeParametersInput{})

	return err //nolint:wrapcheck // warmUntil names the service and side
}

// ssmCorpus is SSM's corpus: hand-written cases only. A case that lists what
// a whole region holds (DescribeParameters, DescribeMaintenanceWindows) runs
// in a region of its own, since the other cases run concurrently in region.
func ssmCorpus(corpusOptions) *corpus {
	c := &corpus{}
	c.cases = append(c.cases, ssmParameterCases()...)
	c.cases = append(c.cases, ssmVersionCases()...)
	c.cases = append(c.cases, ssmListCases()...)
	c.cases = append(c.cases, ssmOtherCases()...)

	return c
}

// paramName is the name of a case's nth parameter: a path under /diff/ derived
// from the case name, so concurrent cases never share one, both sides use the
// same, and GetParametersByPath on the case's path sees only its own.
func paramName(caseName string, n int) string {
	return paramPath(caseName) + "/p" + strconv.Itoa(n)
}

// paramPath is the path a case's parameters sit under.
func paramPath(caseName string) string {
	return "/diff/" + strings.TrimPrefix(caseName, serviceSSM+"/")
}

// ssmFn is the shape of an SSM client method.
type ssmFn[I, O any] = func(context.Context, *I, ...func(*ssm.Options)) (*O, error)

// ssmIn sends fn's calls to another region than the side's default.
func ssmIn[I, O any](r string, fn ssmFn[I, O]) ssmFn[I, O] {
	return func(ctx context.Context, in *I, opts ...func(*ssm.Options)) (*O, error) {
		return fn(ctx, in, append(opts, func(o *ssm.Options) { o.Region = r })...)
	}
}

// putParameter is a PutParameter call.
func putParameter(ctx context.Context, s *Session, in *ssm.PutParameterInput) (*ssm.PutParameterOutput, error) {
	return call(ctx, s, opPutParameter, in, s.side.ssm().PutParameter)
}

// putSetup puts a parameter as a setup call; the run stops when both sides
// refuse it.
func putSetup(ctx context.Context, s *Session, in *ssm.PutParameterInput) {
	s.setup(func() string {
		out, _ := putParameter(ctx, s, in)
		if out == nil {
			return ""
		}

		return aws.ToString(in.Name)
	})
}

// readParameter is a GetParameter call.
func readParameter(ctx context.Context, s *Session, name string, decrypt bool) {
	_, _ = call(ctx, s, opGetParameter, &ssm.GetParameterInput{
		Name: aws.String(name), WithDecryption: aws.Bool(decrypt),
	}, s.side.ssm().GetParameter)
}

// paramCase is a case whose teardown deletes the case's parameters 1 to n, in
// region r ("" for the default), so the case runs again on one server
// (Test_committedKnown).
func paramCase(name, r string, n int, body func(ctx context.Context, s *Session)) *Case {
	return &Case{
		Name: name,
		Body: body,
		Teardown: func(ctx context.Context, s *Session) {
			names := make([]string, 0, n)
			for i := 1; i <= n; i++ {
				names = append(names, paramName(name, i))
			}

			del := s.side.ssm().DeleteParameters
			if r != "" {
				del = ssmIn(r, del)
			}

			_, _ = call(ctx, s, "DeleteParameters", &ssm.DeleteParametersInput{Names: names}, del)
		},
	}
}

// windowID is a maintenance window id: mw- and 17 hex digits.
var windowID = regexp.MustCompile(`\bmw-[0-9a-f]{17}\b`)

// windowIDs writes every maintenance window id in a string as the label of
// the CreateMaintenanceWindow call that answered it, as ssmMessage does.
func windowIDs(l labels, v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}

	return ssmMessage(l, s)
}

// sourceResult writes a SourceResult, JSON text, compactly with sorted keys,
// its createdDate as normalized and a secret ARN's suffix replaced. Text that
// is not a JSON object is compared as sent.
func sourceResult(l labels, v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}

	var doc map[string]any

	err := json.Unmarshal([]byte(s), &doc)
	if err != nil {
		return v
	}

	if _, ok := doc["createdDate"]; ok {
		doc["createdDate"] = normalized
	}

	var text strings.Builder

	enc := json.NewEncoder(&text)
	enc.SetEscapeHTML(false)

	err = enc.Encode(doc)
	if err != nil {
		return v
	}

	return secretsMessage(l, strings.TrimSuffix(text.String(), "\n"))
}

// ssmMessage writes every maintenance window id in a string as the label of
// the case's CreateMaintenanceWindow call that answered it, any other as
// normalized, and a secret ARN's random suffix as Secrets Manager's rules do.
func ssmMessage(l labels, msg string) string {
	msg = windowID.ReplaceAllStringFunc(msg, func(id string) string {
		if label, ok := l[id]; ok {
			return label
		}

		return normalized
	})

	return secretsMessage(l, msg)
}

// ssmCreated names the window a CreateMaintenanceWindow answered, labelled
// "window".
func ssmCreated(op string, out any) []createdID {
	created, ok := out.(*ssm.CreateMaintenanceWindowOutput)
	if op != opCreateWindow || !ok {
		return nil
	}

	return []createdID{{id: aws.ToString(created.WindowId), noun: "window"}}
}

// ssmRules is SSM's normalization (normalize.go). Every body is JSON, so a
// member's wire path is its decoded path. The first rule that matches a path
// applies.
var ssmRules = &serviceRules{
	fields: []rule{
		dateRule,
		nextTokenRule,
		{
			paths: []string{"Parameter.SourceResult", "Parameters.SourceResult"}, labelled: sourceResult,
			why: "a secret reference's GetSecretValue answer as JSON text: compared as its value, written " +
				"compactly with sorted keys, its createdDate the clock at CreateSecret and its ARN's suffix " +
				"replaced; the text's spacing and key order are docs/compat.md's \"The text of SourceResult\" row",
		},
		{
			ops: []string{"GetParameters"}, paths: []string{"Parameters"}, apply: sortList,
			why: "LocalStack answers the found parameters in the order of a Python set, which changes from one " +
				"LocalStack process to the next (docs/compat.md, \"GetParameters order\"); gostack's request " +
				"order is pinned by its unit tests",
		},
		{
			ops: []string{"ListTagsForResource"}, paths: []string{"TagList"}, apply: sortList,
			why: "ListTagsForResource documents no order for a resource's tags, a set keyed by Key; gostack " +
				"lists them by key and LocalStack in the order they were added",
		},
		{
			paths: []string{"**"}, labelled: windowIDs,
			why: "a maintenance window id is mw- and 17 random hex digits chosen at CreateMaintenanceWindow; " +
				"wherever it appears it is written as the call of the case that answered it, <window@#N>, and a " +
				"secret ARN's six random characters are replaced, as in Secrets Manager's rules",
		},
	},
	headers: []header{
		contentTypeHeader,
		requestIDHeader,
	},
	message:    ssmMessage,
	messageWhy: "a maintenance window id is written as its call's label and a secret ARN's suffix replaced",
	created:    ssmCreated,
}
