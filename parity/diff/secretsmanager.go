package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
)

// serviceSecrets is the service name the corpus, the rules and the known file
// use.
const serviceSecrets = "secretsmanager"

// Operation names the cases and rules name more than once.
const (
	opCreateSecret   = "CreateSecret"
	opDescribeSecret = "DescribeSecret"
	opGetSecretValue = "GetSecretValue"
	opPutSecretValue = "PutSecretValue"
	opDeleteSecret   = "DeleteSecret"
	opRandomPassword = "GetRandomPassword"
)

var _ = register(&harnessService{
	name:    serviceSecrets,
	corpus:  secretsCorpus,
	rules:   secretsRules,
	warm:    warmSecrets,
	client:  func(cfg aws.Config) any { return secretsmanager.NewFromConfig(cfg) },
	options: reflect.TypeFor[secretsmanager.Options](),
})

// secrets is the side's Secrets Manager client.
func (sd *side) secrets() *secretsmanager.Client {
	c, _ := sd.clients[serviceSecrets].(*secretsmanager.Client)

	return c
}

// warmSecrets is Secrets Manager's warm-up call, ListSecrets.
func warmSecrets(ctx context.Context, sd *side) error {
	_, err := sd.secrets().ListSecrets(ctx, &secretsmanager.ListSecretsInput{})

	return err //nolint:wrapcheck // warmUntil names the service and side
}

// secretsCorpus is Secrets Manager's corpus: hand-written cases only. A case
// that lists what a whole region holds runs in a region of its own, since the
// other cases run concurrently in region.
func secretsCorpus(corpusOptions) *corpus {
	c := &corpus{}
	c.cases = append(c.cases, secretCases()...)
	c.cases = append(c.cases, secretValueCases()...)
	c.cases = append(c.cases, secretAdminCases()...)

	return c
}

// secretName is the name of a case's nth secret: derived from the case name,
// so concurrent cases never share one and both sides use the same, and ending
// in -<n>, so a partial ARN (the name without the random suffix) never ends
// in six characters the ARN rule would read as that suffix.
func secretName(caseName string, n int) string {
	name := strings.TrimPrefix(caseName, serviceSecrets+"/")

	return "sm-" + strings.NewReplacer("/", "-", "=", "-").Replace(name) + "-" + strconv.Itoa(n)
}

// requestToken is a case's nth ClientRequestToken. The SDK fills a missing
// token with a random UUID, which a version's id then is; a token derived
// from the case gives both sides the same version ids.
func requestToken(caseName string, n int) *string {
	sum := sha256.Sum256([]byte(caseName + "#" + strconv.Itoa(n)))
	h := hex.EncodeToString(sum[:16])

	return aws.String(h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32])
}

// smFn is the shape of a Secrets Manager client method.
type smFn[I, O any] = func(context.Context, *I, ...func(*secretsmanager.Options)) (*O, error)

// smIn sends fn's calls to another region than the side's default.
func smIn[I, O any](r string, fn smFn[I, O]) smFn[I, O] {
	return func(ctx context.Context, in *I, opts ...func(*secretsmanager.Options)) (*O, error) {
		return fn(ctx, in, append(opts, func(o *secretsmanager.Options) { o.Region = r })...)
	}
}

// createSecret creates a secret as a setup call and answers its ARN, "" when
// both sides refused it.
func createSecret(ctx context.Context, s *Session, in *secretsmanager.CreateSecretInput) string {
	return s.setup(func() string {
		out, _ := call(ctx, s, opCreateSecret, in, s.side.secrets().CreateSecret)
		if out == nil {
			return ""
		}

		return aws.ToString(out.ARN)
	})
}

// forceDelete deletes the secret id at once, with no recovery window.
func forceDelete(ctx context.Context, s *Session, id string) {
	_, _ = call(ctx, s, opDeleteSecret, &secretsmanager.DeleteSecretInput{
		SecretId: aws.String(id), ForceDeleteWithoutRecovery: aws.Bool(true),
	}, s.side.secrets().DeleteSecret)
}

func describeSecret(ctx context.Context, s *Session, id string) {
	_, _ = call(ctx, s, opDescribeSecret, &secretsmanager.DescribeSecretInput{SecretId: aws.String(id)},
		s.side.secrets().DescribeSecret)
}

// readValue is a GetSecretValue call.
func readValue(ctx context.Context, s *Session, in *secretsmanager.GetSecretValueInput) {
	_, _ = call(ctx, s, opGetSecretValue, in, s.side.secrets().GetSecretValue)
}

// secretCase is a case whose teardown force-deletes the case's secrets 1 to
// n, so the case runs again on one server (Test_committedKnown).
func secretCase(name string, n int, body func(ctx context.Context, s *Session)) *Case {
	return &Case{
		Name: name,
		Body: body,
		Teardown: func(ctx context.Context, s *Session) {
			for i := 1; i <= n; i++ {
				forceDelete(ctx, s, secretName(name, i))
			}
		},
	}
}

// secretARNTail is the six random characters a secret's ARN
// (arn:aws:secretsmanager:<region>:<account>:secret:<name>-<suffix>) ends
// with, anchored at both ends: the name must be there, and the suffix must
// end the ARN.
var secretARNTail = regexp.MustCompile(
	`(arn:aws:secretsmanager:[a-z0-9-]+:[0-9]{12}:secret:[A-Za-z0-9/_+=.@-]+-)[A-Za-z0-9]{6}([^A-Za-z0-9/_+=.@-]|$)`)

// secretsMessage replaces the random suffix of each secret ARN a string
// names; the rest is compared.
func secretsMessage(_ labels, msg string) string {
	return secretARNTail.ReplaceAllString(msg, "${1}"+normalized+"${2}")
}

// secretARNs replaces the random suffix of each secret ARN in a string
// member, as secretsMessage does in a message.
func secretARNs(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}

	return secretsMessage(nil, s)
}

// charCount replaces a random string with its length in characters:
// "<N chars>".
func charCount(v any) any {
	s, ok := v.(string)
	if !ok {
		return normalized
	}

	return "<" + strconv.Itoa(utf8.RuneCountInString(s)) + " chars>"
}

// nextTokenRule is the continuation token, a rule Secrets Manager and SSM
// share.
var nextTokenRule = rule{paths: []string{"NextToken"}, apply: replace, why: whyContinuation}

// secretsRules is Secrets Manager's normalization (normalize.go). Every body
// is JSON, so a member's wire path is its decoded path. The first rule that
// matches a path applies.
var secretsRules = &serviceRules{
	fields: []rule{
		{
			paths: []string{
				"**.CreatedDate", "**.LastChangedDate", "**.LastAccessedDate", "**.LastRotatedDate", "**.DeletedDate",
			},
			apply: replace, why: whyKMSDate,
		},
		{
			ops: []string{opDeleteSecret}, paths: []string{"DeletionDate"}, apply: replace,
			why: "the clock at the call plus the recovery window; the delete case checks on each side that a " +
				"seven-day window puts it about seven days after the call, recording it as a fact",
		},
		{
			ops: []string{opRandomPassword}, paths: []string{"RandomPassword"}, apply: charCount,
			why: "a random password, compared by length; the password case checks on each side which kinds of " +
				"character it holds against what the request excluded, recording each as a fact",
		},
		{
			ops: []string{"GetResourcePolicy"}, paths: []string{"ResourcePolicy"}, apply: canonicalJSON,
			why: "a JSON document in a string, compared as its value: neither server documents its spacing or " +
				"member order",
		},
		{
			ops: []string{"ListSecretVersionIds"}, paths: []string{"Versions"}, apply: sortList,
			why: "both servers list versions newest first by a CreatedDate in whole seconds, and versions of one " +
				"second in the order they were made, so whether a case's calls cross a second decides the order",
		},
		nextTokenRule,
		{
			paths: []string{"**"}, apply: secretARNs,
			why: "a secret ARN ends with six random characters chosen at CreateSecret; they are replaced " +
				"wherever an ARN appears, and the rest of the ARN is compared",
		},
	},
	headers: []header{
		contentTypeHeader,
		requestIDHeader,
	},
	message:    secretsMessage,
	messageWhy: "a secret ARN's random suffix is replaced; the rest of the message is compared",
}
