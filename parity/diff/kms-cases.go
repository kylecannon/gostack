package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
)

// The regions of the cases that list what a whole region holds.
const (
	regionListKeys    = "eu-west-3"
	regionListAliases = "eu-north-1"
)

// AWS's documented limits, which the cases probe at and one past.
const (
	descriptionMax  = 8192
	pendingDaysMin  = 7
	pendingDaysMax  = 30
	kmsTagKeyMax    = 128
	plaintextMax    = 4096
	keysToList      = 3
	rotationDays    = 90
	rotationDaysBad = 5
)

// kmsUnknown is an enum value no KMS enum holds.
const kmsUnknown = "NOPE"

func kmsKeyCases() []*Case {
	return []*Case{
		createKeyCase(), createKeyInvalidCase(), describeKeyCase(), listKeysCase(),
		disableKeyCase(), deletionCase(), updateDescriptionCase(),
	}
}

// createKeyCase creates a key with each optional parameter in turn.
func createKeyCase() *Case {
	return &Case{
		Name: "kms/key/create",
		Body: func(ctx context.Context, s *Session) {
			for _, in := range []*kms.CreateKeyInput{
				{},
				{Description: aws.String("a key")},
				{Description: aws.String(strings.Repeat("d", descriptionMax))},
				specKey(types.KeySpecRsa2048, types.KeyUsageTypeSignVerify),
				specKey(types.KeySpecRsa2048, types.KeyUsageTypeEncryptDecrypt),
				specKey(types.KeySpecEccNistP256, types.KeyUsageTypeSignVerify),
				specKey(types.KeySpecEccNistP256, types.KeyUsageTypeKeyAgreement),
				specKey(types.KeySpecHmac256, types.KeyUsageTypeGenerateVerifyMac),
				{KeyUsage: types.KeyUsageTypeEncryptDecrypt},
				{Origin: types.OriginTypeExternal},
				{MultiRegion: aws.Bool(true)},
				{Tags: []types.Tag{kmsTag("b", "2"), kmsTag("a", "1"), kmsTag("c", "")}},
				{Policy: aws.String(keyPolicy("kms:*")), BypassPolicyLockoutSafetyCheck: true},
			} {
				_, _ = call(ctx, s, opCreateKey, in, s.side.kms().CreateKey)
			}
		},
	}
}

// createKeyInvalidCase sends CreateKey what it refuses.
func createKeyInvalidCase() *Case {
	return &Case{
		Name: "kms/key/create-invalid",
		Body: func(ctx context.Context, s *Session) {
			for _, in := range []*kms.CreateKeyInput{
				{Description: aws.String(strings.Repeat("d", descriptionMax+1))},
				{KeySpec: kmsUnknown},
				{KeyUsage: kmsUnknown},
				specKey(types.KeySpecHmac256, types.KeyUsageTypeEncryptDecrypt),
				specKey(types.KeySpecSymmetricDefault, types.KeyUsageTypeSignVerify),
				specKey(types.KeySpecEccNistP256, types.KeyUsageTypeEncryptDecrypt),
				{Origin: kmsUnknown},
				{Tags: []types.Tag{kmsTag("aws:reserved", "v")}},
				{Tags: []types.Tag{kmsTag(strings.Repeat("k", kmsTagKeyMax+1), "v")}},
				{Tags: []types.Tag{kmsTag("dup", "1"), kmsTag("dup", "2")}},
				{Policy: aws.String("not json")},
			} {
				_, _ = call(ctx, s, opCreateKey, in, s.side.kms().CreateKey)
			}
		},
	}
}

// describeKeyCase describes a key by every form DescribeKey takes, and by
// ids no key has.
func describeKeyCase() *Case {
	const name = "kms/key/describe"

	alias := aliasName(name, "")

	return keyCase(name, nil, func(ctx context.Context, s *Session, id string) {
		createAlias(ctx, s, alias, id)

		for _, ref := range []string{
			id, keyARN(region, id), alias, aliasARN(region, alias),
			noKey, keyARN(region, noKey), aliasName(name, "-missing"), "not-a-key", "",
			keyARN("eu-west-1", id), "arn:aws:kms:" + region + ":" + account + ":nope/" + id,
		} {
			describeKey(ctx, s, ref)
		}

		_, _ = call(ctx, s, opDescribeKey, &kms.DescribeKeyInput{}, s.side.kms().DescribeKey)
		deleteAlias(ctx, s, alias)
	})
}

// listKeysCase lists a region of its own before and after it holds keys.
func listKeysCase() *Case {
	return &Case{
		Name: "kms/key/list",
		Body: func(ctx context.Context, s *Session) {
			list := kmsIn(regionListKeys, s.side.kms().ListKeys)
			create := kmsIn(regionListKeys, s.side.kms().CreateKey)

			_, _ = call(ctx, s, "ListKeys", &kms.ListKeysInput{}, list)

			for range keysToList {
				_, _ = call(ctx, s, opCreateKey, &kms.CreateKeyInput{}, create)
			}

			_, _ = call(ctx, s, "ListKeys", &kms.ListKeysInput{}, list)
		},
	}
}

// disableKeyCase moves a key between enabled and disabled and uses it in
// each state.
func disableKeyCase() *Case {
	return keyCase("kms/key/state/disable", nil, func(ctx context.Context, s *Session, id string) {
		disable := func() {
			_, _ = call(ctx, s, "DisableKey", &kms.DisableKeyInput{KeyId: aws.String(id)}, s.side.kms().DisableKey)
		}
		enable := func(ref string) {
			_, _ = call(ctx, s, "EnableKey", &kms.EnableKeyInput{KeyId: aws.String(ref)}, s.side.kms().EnableKey)
		}

		disable()
		describeKey(ctx, s, id)
		encrypt(ctx, s, plain(id))
		disable()
		enable(id)
		enable(id)
		describeKey(ctx, s, id)
		encrypt(ctx, s, plain(id))
		enable(noKey)
		_, _ = call(ctx, s, "DisableKey", &kms.DisableKeyInput{KeyId: aws.String(noKey)}, s.side.kms().DisableKey)
	})
}

// deletionCase schedules a key's deletion, uses it while pending and cancels
// the deletion. The DeletionDate is normalized, so a fact checks, on each side,
// that a window of seven days puts it about seven days after the call.
func deletionCase() *Case {
	return keyCase("kms/key/state/deletion", nil, func(ctx context.Context, s *Session, id string) {
		schedule := func(days *int32) *kms.ScheduleKeyDeletionOutput {
			out, _ := call(ctx, s, "ScheduleKeyDeletion",
				&kms.ScheduleKeyDeletionInput{KeyId: aws.String(id), PendingWindowInDays: days},
				s.side.kms().ScheduleKeyDeletion)

			return out
		}
		cancel := func(ref string) {
			_, _ = call(ctx, s, "CancelKeyDeletion", &kms.CancelKeyDeletionInput{KeyId: aws.String(ref)},
				s.side.kms().CancelKeyDeletion)
		}

		cancel(id)
		schedule(aws.Int32(pendingDaysMin - 1))
		schedule(aws.Int32(pendingDaysMax + 1))
		at := time.Now()
		week := schedule(aws.Int32(pendingDaysMin))
		schedule(nil)
		describeKey(ctx, s, id)
		encrypt(ctx, s, plain(id))
		_, _ = call(ctx, s, "EnableKey", &kms.EnableKeyInput{KeyId: aws.String(id)}, s.side.kms().EnableKey)
		cancel(id)
		describeKey(ctx, s, id)
		cancel(noKey)
		s.fact("ScheduleKeyDeletion PendingWindowInDays=7 deletes about 7 days after the call",
			deletionIn(week, at))
	})
}

// deletionIn answers whether a ScheduleKeyDeletion answer's DeletionDate lies
// the shortest window, pendingDaysMin days, after at, give or take a day:
// "about 7 days", or what it holds.
func deletionIn(out *kms.ScheduleKeyDeletionOutput, at time.Time) string {
	if out == nil || out.DeletionDate == nil {
		return "no DeletionDate"
	}

	got := out.DeletionDate.Sub(at)
	want := pendingDaysMin * day

	if got >= want-day && got <= want+day {
		return fmt.Sprintf("about %d days", pendingDaysMin)
	}

	return got.Round(time.Hour).String() + " after the call"
}

// day is a calendar day, as a deletion window counts it.
const day = 24 * time.Hour

// updateDescriptionCase changes a key's description.
func updateDescriptionCase() *Case {
	return keyCase("kms/key/description", nil, func(ctx context.Context, s *Session, id string) {
		for _, in := range []*kms.UpdateKeyDescriptionInput{
			{KeyId: aws.String(id), Description: aws.String("new")},
			{KeyId: aws.String(id), Description: aws.String("")},
			{KeyId: aws.String(id), Description: aws.String(strings.Repeat("d", descriptionMax+1))},
			{KeyId: aws.String(id)},
			{KeyId: aws.String(noKey), Description: aws.String("x")},
		} {
			_, _ = call(ctx, s, "UpdateKeyDescription", in, s.side.kms().UpdateKeyDescription)
		}

		describeKey(ctx, s, id)
		// Neither a key nor a Description: the request is refused before the
		// key is looked up.
		_, _ = call(ctx, s, "UpdateKeyDescription", &kms.UpdateKeyDescriptionInput{KeyId: aws.String(noKey)},
			s.side.kms().UpdateKeyDescription)
	})
}

func kmsAliasCases() []*Case {
	return []*Case{aliasCase(), aliasFormsCase(), listAliasesCase()}
}

// aliasCase creates, moves and deletes aliases, and sends the names and
// targets an alias refuses.
func aliasCase() *Case {
	const name = "kms/alias/crud"

	alias := aliasName(name, "")

	return keyCase(name, nil, func(ctx context.Context, s *Session, id string) {
		other := createKey(ctx, s, second(&kms.CreateKeyInput{}))
		update := func(target string) {
			_, _ = call(ctx, s, "UpdateAlias",
				&kms.UpdateAliasInput{AliasName: aws.String(alias), TargetKeyId: aws.String(target)}, s.side.kms().UpdateAlias)
		}

		createAlias(ctx, s, alias, id)
		createAlias(ctx, s, alias, other)
		createAlias(ctx, s, aliasName(name, "-arn"), keyARN(region, id))
		createAlias(ctx, s, aliasName(name, "-alias"), alias)
		createAlias(ctx, s, kmsName(name), id)
		createAlias(ctx, s, "alias/aws/"+kmsName(name), id)
		createAlias(ctx, s, aliasName(name, "-missing"), noKey)
		createAlias(ctx, s, aliasName(name, " bad"), id)
		describeKey(ctx, s, alias)
		update(other)
		describeKey(ctx, s, alias)
		update(noKey)
		listAliasesOf(ctx, s, id)
		listAliasesOf(ctx, s, other)
		deleteAlias(ctx, s, alias)
		deleteAlias(ctx, s, alias)
		deleteAlias(ctx, s, aliasName(name, "-arn"))
		describeKey(ctx, s, alias)
	})
}

func listAliasesOf(ctx context.Context, s *Session, id string) {
	_, _ = call(ctx, s, "ListAliases", &kms.ListAliasesInput{KeyId: aws.String(id)}, s.side.kms().ListAliases)
}

// aliasFormsCase uses a key through each form of reference an operation
// takes: key id, key ARN, alias name and alias ARN.
func aliasFormsCase() *Case {
	const name = "kms/alias/forms"

	alias := aliasName(name, "")

	return keyCase(name, nil, func(ctx context.Context, s *Session, id string) {
		createAlias(ctx, s, alias, id)

		for _, ref := range []string{id, keyARN(region, id), alias, aliasARN(region, alias)} {
			blob := encrypt(ctx, s, plain(ref))
			decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: blob, KeyId: aws.String(ref)})
			_, _ = call(ctx, s, "GetKeyRotationStatus", &kms.GetKeyRotationStatusInput{KeyId: aws.String(ref)},
				s.side.kms().GetKeyRotationStatus)
			_, _ = call(ctx, s, "DisableKey", &kms.DisableKeyInput{KeyId: aws.String(ref)}, s.side.kms().DisableKey)
			_, _ = call(ctx, s, "EnableKey", &kms.EnableKeyInput{KeyId: aws.String(ref)}, s.side.kms().EnableKey)
			_, _ = call(ctx, s, "ListResourceTags", &kms.ListResourceTagsInput{KeyId: aws.String(ref)},
				s.side.kms().ListResourceTags)
			_, _ = call(ctx, s, "GetKeyPolicy",
				&kms.GetKeyPolicyInput{KeyId: aws.String(ref), PolicyName: aws.String("default")},
				s.side.kms().GetKeyPolicy)
		}

		deleteAlias(ctx, s, alias)
	})
}

// listAliasesCase lists a region of its own before and after it holds an
// alias.
func listAliasesCase() *Case {
	const name = "kms/alias/list"

	return &Case{
		Name: name,
		Body: func(ctx context.Context, s *Session) {
			list := kmsIn(regionListAliases, s.side.kms().ListAliases)

			_, _ = call(ctx, s, "ListAliases", &kms.ListAliasesInput{}, list)

			var out *kms.CreateKeyOutput

			s.setup(func() {
				out, _ = call(ctx, s, opCreateKey, &kms.CreateKeyInput{}, kmsIn(regionListAliases, s.side.kms().CreateKey))
			})

			id := noKey
			if out != nil && out.KeyMetadata != nil {
				id = aws.ToString(out.KeyMetadata.KeyId)
			}

			_, _ = call(ctx, s, opCreateAlias,
				&kms.CreateAliasInput{AliasName: aws.String(aliasName(name, "")), TargetKeyId: aws.String(id)},
				kmsIn(regionListAliases, s.side.kms().CreateAlias))
			_, _ = call(ctx, s, "ListAliases", &kms.ListAliasesInput{}, list)
		},
	}
}

func kmsTagCases() []*Case {
	return []*Case{
		keyCase("kms/tag/crud", nil, func(ctx context.Context, s *Session, id string) {
			listTagsOf := func() {
				_, _ = call(ctx, s, "ListResourceTags", &kms.ListResourceTagsInput{KeyId: aws.String(id)},
					s.side.kms().ListResourceTags)
			}

			listTagsOf()
			tagKey(ctx, s, id, kmsTag("b", "2"), kmsTag("a", "1"), kmsTag("c", ""))
			listTagsOf()
			tagKey(ctx, s, id, kmsTag("a", "changed"))
			untagKey(ctx, s, id, "b", "missing")
			listTagsOf()
			tagKey(ctx, s, id, kmsTag("aws:reserved", "v"))
			tagKey(ctx, s, id, kmsTag(strings.Repeat("k", kmsTagKeyMax+1), "v"))
			tagKey(ctx, s, id, kmsTag(strings.Repeat("k", kmsTagKeyMax), "v"))
			tagKey(ctx, s, id)
			untagKey(ctx, s, id)
			tagKey(ctx, s, noKey, kmsTag("a", "1"))
			untagKey(ctx, s, noKey, "a")
			listTagsOf()
		}),
	}
}

func tagKey(ctx context.Context, s *Session, id string, tags ...types.Tag) {
	_, _ = call(ctx, s, "TagResource", &kms.TagResourceInput{KeyId: aws.String(id), Tags: tags},
		s.side.kms().TagResource)
}

func untagKey(ctx context.Context, s *Session, id string, keys ...string) {
	_, _ = call(ctx, s, "UntagResource", &kms.UntagResourceInput{KeyId: aws.String(id), TagKeys: keys},
		s.side.kms().UntagResource)
}

// keyPolicy is a key policy allowing the account's root action on the key.
func keyPolicy(action string) string {
	return `{"Version":"2012-10-17","Statement":[{"Sid":"root","Effect":"Allow",` +
		`"Principal":{"AWS":"arn:aws:iam::` + account + `:root"},"Action":"` + action + `","Resource":"*"}]}`
}

// plain is an Encrypt of a short fixed plaintext under ref.
func plain(ref string) *kms.EncryptInput {
	return &kms.EncryptInput{KeyId: aws.String(ref), Plaintext: []byte("hello")}
}
