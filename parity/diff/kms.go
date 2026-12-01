package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
	"github.com/kylecannon/gostack/internal/service"
	gostackkms "github.com/kylecannon/gostack/internal/service/kms"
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
	name:   serviceKMS,
	corpus: kmsCorpus,
	rules:  kmsRules,
	warm:   warmKMS,
	client: func(cfg aws.Config) any { return kms.NewFromConfig(cfg) },
	gostack: func() gostackServices {
		return gostackServices{regs: []service.Registration{gostackkms.New(func(string) {}).Registration()}}
	},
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
	c := &corpus{service: serviceKMS}
	c.cases = append(c.cases, kmsKeyCases()...)
	c.cases = append(c.cases, kmsAliasCases()...)
	c.cases = append(c.cases, kmsTagCases()...)
	c.cases = append(c.cases, kmsGrantCases()...)
	c.cases = append(c.cases, kmsPolicyCases()...)
	c.cases = append(c.cases, kmsCryptoCases()...)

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
	var out *kms.CreateKeyOutput

	s.setup(func() { out, _ = call(ctx, s, opCreateKey, in, s.side.kms().CreateKey) })

	if out == nil || out.KeyMetadata == nil || out.KeyMetadata.KeyId == nil {
		return noKey
	}

	return *out.KeyMetadata.KeyId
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
	whyKMSRandom = "random bytes each server draws for itself, compared for presence only; " +
		"the cases decrypt, verify or reuse them on the side that made them"
	whyGrant = "a random id or token chosen at CreateGrant"
)

// kmsKeyID is a key id: a random UUID, or mrk- and 32 hex digits for a
// multi-Region key.
var kmsKeyID = regexp.MustCompile(
	`\b(?:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|mrk-[0-9a-f]{32})\b`)

// keyIDs replaces every key id in a string, as a member, an ARN or a list of
// them, and leaves the rest of the string compared; noKey, the id no side
// holds, is kept.
func keyIDs(v any) any {
	s, ok := v.(string)
	if !ok {
		return v
	}

	return kmsMessage(s)
}

// kmsMessage replaces every key id in an error message, as keyIDs does in a
// member.
func kmsMessage(msg string) string {
	return kmsKeyID.ReplaceAllStringFunc(msg, func(id string) string {
		if id == noKey {
			return id
		}

		return normalized
	})
}

// kmsRules is KMS's normalization (normalize.go). Every body is JSON, so a
// member's wire path is its decoded path.
var kmsRules = &serviceRules{
	fields: []rule{
		{paths: []string{"**.*Date"}, apply: replace, why: whyKMSDate},
		{
			paths: []string{
				"CiphertextBlob", "Signature", "Mac", "PublicKey", "PrivateKeyCiphertextBlob", "PrivateKeyPlaintext",
			},
			apply: replace, why: whyKMSRandom,
		},
		{
			ops:   []string{opGenDataKey, "GenerateDataKeyPair", opGenRandom},
			paths: []string{"Plaintext"}, apply: replace,
			why: "a random data key or random bytes; Decrypt's plaintext is compared",
		},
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
			paths: []string{"**"}, apply: keyIDs,
			why: "a key id is a random UUID chosen at CreateKey, mrk- and 32 hex digits for a multi-Region key; " +
				"it is replaced wherever it appears, and the rest of an ARN or string is compared",
		},
	},
	headers: []header{
		contentTypeHeader,
		requestIDHeader,
	},
	message:    kmsMessage,
	messageWhy: "a key id is replaced; the rest of the message is compared",
}
