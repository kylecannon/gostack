package main

import (
	"cmp"
	"context"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
)

// serviceKMS is the service name the corpus, the rules and the known file use.
const serviceKMS = "kms"

// Operation names the cases and rules name more than once.
const (
	opCreateKey   = "CreateKey"
	opDescribeKey = "DescribeKey"
	opEncrypt     = "Encrypt"
	opDecrypt     = "Decrypt"
	opReEncrypt   = "ReEncrypt"
	opGenDataKey  = "GenerateDataKey"
	opGenRandom   = "GenerateRandom"
	opCreateAlias = "CreateAlias"
	opCreateGrant = "CreateGrant"
	opListGrants  = "ListGrants"
	opSign        = "Sign"
	opVerify      = "Verify"
	opGenerateMac = "GenerateMac"
	opVerifyMac   = "VerifyMac"
)

// noKey is a key id that no side holds: a case that needs a key goes on with
// it when CreateKey answered none, and the calls after it show the difference.
const noKey = "00000000-0000-0000-0000-000000000000"

var _ = register(&harnessService{
	name:    serviceKMS,
	corpus:  kmsCorpus,
	rules:   kmsRules,
	warm:    warmKMS,
	client:  func(cfg aws.Config) any { return kms.NewFromConfig(cfg) },
	options: reflect.TypeFor[kms.Options](),
})

// kms is the side's KMS client.
func (sd *side) kms() *kms.Client {
	c, _ := sd.clients[serviceKMS].(*kms.Client)

	return c
}

// kmsCorpus is KMS's corpus: hand-written cases only. A case that lists what
// a whole region holds (ListKeys, ListAliases) runs in a region of its own,
// since the other cases run concurrently in region.
func kmsCorpus(corpusOptions) *corpus {
	c := &corpus{}
	c.cases = append(c.cases, kmsKeyCases()...)
	c.cases = append(c.cases, kmsAliasCases()...)
	c.cases = append(c.cases, kmsTagCases()...)
	c.cases = append(c.cases, kmsGrantCases()...)
	c.cases = append(c.cases, kmsPolicyCases()...)
	c.cases = append(c.cases, kmsCryptoCases()...)
	c.cases = append(c.cases, kmsMatrixCases()...)
	c.cases = append(c.cases, kmsCrossCases()...)
	c.cases = append(c.cases, kmsLimitCases()...)
	c.cases = append(c.cases, kmsEnforcementCases()...)

	return c
}

// warmKMS waits until both sides answer ListKeys. Nothing is recorded.
func warmKMS(ctx context.Context, a, b *side) error {
	for _, sd := range []*side{a, b} {
		deadline := time.Now().Add(warmTimeout)

		for {
			_, err := sd.kms().ListKeys(ctx, &kms.ListKeysInput{})
			if err == nil {
				break
			}

			if time.Now().After(deadline) || ctx.Err() != nil {
				return fmt.Errorf("side %s never answered ListKeys: %w", sd.label, err)
			}

			select {
			case <-ctx.Done():
			case <-time.After(pollInterval):
			}
		}
	}

	return nil
}

// kmsFn is the shape of a KMS client method.
type kmsFn[I, O any] = func(context.Context, *I, ...func(*kms.Options)) (*O, error)

// kmsIn sends fn's calls to another region than the side's default.
func kmsIn[I, O any](r string, fn kmsFn[I, O]) kmsFn[I, O] {
	return func(ctx context.Context, in *I, opts ...func(*kms.Options)) (*O, error) {
		return fn(ctx, in, append(opts, func(o *kms.Options) { o.Region = r })...)
	}
}

// kmsName derives a resource name from a case name, so each concurrent case
// has its own alias and both sides use the same name.
func kmsName(caseName string) string {
	name := strings.TrimPrefix(caseName, serviceKMS+"/")

	return strings.NewReplacer("/", "-", "=", "-", " ", "-", ".", "-").Replace(name)
}

// aliasName is the alias a case owns, with suffix appended.
func aliasName(caseName, suffix string) string { return "alias/" + kmsName(caseName) + suffix }

// keyARN is the ARN of key id in region r.
func keyARN(r, id string) string { return "arn:aws:kms:" + r + ":" + account + ":key/" + id }

// aliasARN is the ARN of alias name ("alias/...") in region r.
func aliasARN(r, name string) string { return "arn:aws:kms:" + r + ":" + account + ":" + name }

// createKey creates a key as a setup call and answers its id, or noKey when
// the call answered none: a CreateKey the later calls need runs as setup, so a
// refusal on both sides stops the run.
func createKey(ctx context.Context, s *Session, in *kms.CreateKeyInput) string {
	id := s.setup(func() string {
		out, _ := call(ctx, s, opCreateKey, in, s.side.kms().CreateKey)

		return keyIDOf(out)
	})

	return cmp.Or(id, noKey)
}

// keyIDOf is the key id a CreateKey answered, "" for none.
func keyIDOf(out *kms.CreateKeyOutput) string {
	if out == nil || out.KeyMetadata == nil {
		return ""
	}

	return aws.ToString(out.KeyMetadata.KeyId)
}

// keyCase is a case with a key of its own, created with in (a symmetric
// encryption key when in is nil) as the body's first call.
func keyCase(name string, in *kms.CreateKeyInput, body func(ctx context.Context, s *Session, id string)) *Case {
	return &Case{
		Name: name,
		Body: func(ctx context.Context, s *Session) {
			req := in
			if req == nil {
				req = &kms.CreateKeyInput{}
			}

			body(ctx, s, createKey(ctx, s, req))
		},
	}
}

// specKey is a CreateKeyInput for a key of spec and usage.
func specKey(spec types.KeySpec, usage types.KeyUsageType) *kms.CreateKeyInput {
	return &kms.CreateKeyInput{KeySpec: spec, KeyUsage: usage}
}

// second is in with the Description of a case's second key, so an answer
// that names the other of a case's two keys differs in its description as
// well as its label.
func second(in *kms.CreateKeyInput) *kms.CreateKeyInput {
	out := *in
	out.Description = aws.String("the case's second key")

	return &out
}

func describeKey(ctx context.Context, s *Session, id string) {
	_, _ = call(ctx, s, opDescribeKey, &kms.DescribeKeyInput{KeyId: aws.String(id)}, s.side.kms().DescribeKey)
}

func createAlias(ctx context.Context, s *Session, name, target string) {
	_, _ = call(ctx, s, opCreateAlias, &kms.CreateAliasInput{AliasName: aws.String(name), TargetKeyId: aws.String(target)},
		s.side.kms().CreateAlias)
}

func deleteAlias(ctx context.Context, s *Session, name string) {
	_, _ = call(ctx, s, "DeleteAlias", &kms.DeleteAliasInput{AliasName: aws.String(name)}, s.side.kms().DeleteAlias)
}

func encrypt(ctx context.Context, s *Session, in *kms.EncryptInput) []byte {
	out, _ := call(ctx, s, opEncrypt, in, s.side.kms().Encrypt)
	if out == nil {
		return nil
	}

	return out.CiphertextBlob
}

func decrypt(ctx context.Context, s *Session, in *kms.DecryptInput) {
	_, _ = call(ctx, s, opDecrypt, in, s.side.kms().Decrypt)
}

func kmsTag(k, v string) types.Tag { return types.Tag{TagKey: aws.String(k), TagValue: aws.String(v)} }

// The values the KMS rules normalize, and why.
const (
	whyKMSDate   = "the clock at the call, which a wire body carries as a number"
	whyKMSRandom = "random bytes each server draws for itself, compared for presence only; a case that reads " +
		"them back does so on the side that made them: it decrypts the ciphertext, verifies the signature or MAC, " +
		"and the data key case decrypts every data key and ReEncrypt result, recording each as a fact"
	whyGrant = "a random id or token chosen at CreateGrant"
)

// kmsKeyID is a key id: a random UUID, or mrk- and 32 hex digits for a
// multi-Region key.
var kmsKeyID = regexp.MustCompile(
	`\b(?:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|mrk-[0-9a-f]{32})\b`)

// keyIDs writes every key id in a string, as a member, an ARN or a list of
// them, as kmsMessage does, and leaves the rest of the string compared.
func keyIDs(l labels, v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}

	return kmsMessage(l, s)
}

// kmsMessage writes every key id in a string as the label of the CreateKey
// call of the case that answered it, "<key@#N>" (mrk-<key@#N> for a
// multi-Region key), and any other key id as normalized; noKey, the id no
// side holds, is kept.
func kmsMessage(l labels, msg string) string {
	return kmsKeyID.ReplaceAllStringFunc(msg, func(id string) string {
		label, ok := l[id]

		switch {
		case id == noKey:
			return id
		case !ok:
			return normalized
		case strings.HasPrefix(id, mrkPrefix):
			return mrkPrefix + label
		default:
			return label
		}
	})
}

// mrkPrefix starts a multi-Region key's id.
const mrkPrefix = "mrk-"

// kmsCreated names the key a CreateKey answered, labelled "key".
func kmsCreated(op string, out any) []createdID {
	created, ok := out.(*kms.CreateKeyOutput)
	if op != opCreateKey || !ok {
		return nil
	}

	return []createdID{{id: keyIDOf(created), noun: "key"}}
}

// kmsRules is KMS's normalization (normalize.go). Every body is JSON, so a
// member's wire path is its decoded path. The first rule that matches a path
// applies.
var kmsRules = &serviceRules{
	fields: []rule{
		{paths: []string{"**.*Date"}, apply: replace, why: whyKMSDate},
		{
			ops:   []string{opGenDataKey, opGenRandom},
			paths: []string{"Plaintext"}, apply: byteCount,
			why: "a random data key or random bytes, compared by length; Decrypt's plaintext is compared",
		},
		{
			ops: []string{opGenerateMac}, paths: []string{"Mac"}, apply: byteCount,
			why: "a MAC of a random key, compared by length",
		},
		{paths: []string{"CiphertextBlob", "Signature", "Mac"}, apply: replace, why: whyKMSRandom},
		{
			paths: []string{"**.CurrentKeyMaterialId", "**.KeyMaterialId"}, apply: replace,
			why: "a digest of the key's random material",
		},
		{paths: []string{"GrantId", "GrantToken", "GrantTokens", "Grants.GrantId"}, apply: replace, why: whyGrant},
		{
			ops: []string{"GetKeyPolicy"}, paths: []string{"Policy"}, apply: canonicalJSON,
			why: "a JSON document in a string, compared as its value: LocalStack writes Python's json.dumps " +
				"spacing and member order, and AWS documents neither",
		},
		{
			ops:   []string{opGetPublicKey, opDeriveSecret, opImportParams},
			paths: []string{"PublicKey"}, apply: byteCount,
			why: "a public key of a key pair each server makes for itself, or the harness's own peer key, " +
				"compared by length; the matrix and cross cases check each side's against its signatures, " +
				"shared secrets and the key material it imported, recording each as a fact",
		},
		{
			ops: []string{opDeriveSecret}, paths: []string{"SharedSecret"}, apply: byteCount,
			why: "a secret of the side's own key pair, compared by length and checked against the side's " +
				"public key as a fact",
		},
		{
			ops:   []string{opImportParams, opImportMaterial},
			paths: []string{"ImportToken", "EncryptedKeyMaterial", "ParametersValidTo"}, apply: replace,
			why: "an import token, material wrapped under the side's own wrapping key, and the clock at the " +
				"call; a fact records how long the parameters stay valid",
		},
		{
			ops: []string{opListGrants, "ListRetirableGrants"}, paths: []string{"Marker", "NextMarker"}, apply: replace,
			why: whyGrant + ", which a grant listing's marker is",
		},
		{
			paths: []string{"**"}, labelled: keyIDs,
			why: "a key id is a random UUID chosen at CreateKey, mrk- and 32 hex digits for a multi-Region key; " +
				"wherever it appears it is written as the CreateKey call of the case that answered it, <key@#N>, " +
				"so two keys of a case are told apart, and the rest of an ARN or string is compared",
		},
	},
	headers: []header{
		contentTypeHeader,
		requestIDHeader,
	},
	message:    kmsMessage,
	messageWhy: "a key id is written as its CreateKey call's label; the rest of the message is compared",
	created:    kmsCreated,
}
