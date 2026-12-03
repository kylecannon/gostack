package main

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
)

// regionPaging is the region of the case that pages through ListKeys, which
// lists what a whole region holds.
const regionPaging = "ap-northeast-3"

// The limits the paging and limit cases probe, at and one past: the model's
// LimitType is 1 to 1000, GenerateRandom's NumberOfBytes 1 to 1024, an alias
// name, a grant name and a tag value at most 256 characters, a grant token
// list at most 10 tokens, and a key at most 50 tags.
const (
	listLimitMax    = 1000
	randomMax       = 1024
	nameMax         = 256
	grantTokensMax  = 10
	tagsPerKeyMax   = 50
	pagedItems      = 3
	pagingPrincipal = "arn:aws:iam::" + account + ":role/paging"
)

// badMarker is a Marker no listing answered.
const badMarker = "not-a-marker"

func kmsLimitCases() []*Case {
	return []*Case{
		listKeysPagingCase(), listAliasesPagingCase(), listGrantsPagingCase(), listTagsPagingCase(),
		listPoliciesCase(), limitsCase(),
	}
}

// limitsFor is each Limit a list case sends once the pages are done: the
// model's range, 1 to 1000, at its ends and past them on both sides.
var limitsFor = []int32{-1, 0, 1, listLimitMax, listLimitMax + 1}

// pageAll calls list pagedItems times with Limit 1 and each NextMarker: the
// last page has no NextMarker when the list holds the case's items alone.
// list answers the call's NextMarker. The count is fixed, so a later call
// keeps its index when the list holds more, as ListKeys does when the case
// runs again on one server (Test_committedKnown): keys are never removed.
func pageAll(list func(limit *int32, marker *string) *string) {
	var marker *string

	for range pagedItems {
		marker = list(aws.Int32(1), marker)
	}
}

// listKeysPagingCase pages through a region of its own one key at a time.
func listKeysPagingCase() *Case {
	return &Case{
		Name: "kms/list/keys-paging",
		Body: func(ctx context.Context, s *Session) {
			create := kmsIn(regionPaging, s.side.kms().CreateKey)
			for range pagedItems {
				s.setup(func() string {
					out, _ := call(ctx, s, opCreateKey, &kms.CreateKeyInput{}, create)
					if out == nil || out.KeyMetadata == nil {
						return ""
					}

					return aws.ToString(out.KeyMetadata.KeyId)
				})
			}

			list := func(limit *int32, marker *string) *string {
				out, _ := call(ctx, s, "ListKeys", &kms.ListKeysInput{Limit: limit, Marker: marker},
					kmsIn(regionPaging, s.side.kms().ListKeys))
				if out == nil {
					return nil
				}

				return out.NextMarker
			}

			pageAll(list)

			for _, n := range limitsFor {
				list(aws.Int32(n), nil)
			}

			list(aws.Int32(1), aws.String(badMarker))
		},
	}
}

// listAliasesPagingCase pages through a key's aliases.
func listAliasesPagingCase() *Case {
	const name = "kms/list/aliases-paging"

	return keyCase(name, nil, func(ctx context.Context, s *Session, id string) {
		for i := range pagedItems {
			createAlias(ctx, s, aliasName(name, "-"+strconv.Itoa(i)), id)
		}

		list := func(limit *int32, marker *string) *string {
			out, _ := call(ctx, s, "ListAliases", &kms.ListAliasesInput{KeyId: aws.String(id), Limit: limit, Marker: marker},
				s.side.kms().ListAliases)
			if out == nil {
				return nil
			}

			return out.NextMarker
		}

		pageAll(list)

		for _, n := range limitsFor {
			list(aws.Int32(n), nil)
		}

		list(aws.Int32(1), aws.String(badMarker))
		longest := "alias/" + strings.Repeat("a", nameMax-len("alias/"))
		createAlias(ctx, s, longest, id)
		createAlias(ctx, s, "alias/"+strings.Repeat("a", nameMax+1-len("alias/")), id)

		// Alias names are the region's, so the next run of the case on one
		// server must find them free.
		for i := range pagedItems {
			deleteAlias(ctx, s, aliasName(name, "-"+strconv.Itoa(i)))
		}

		deleteAlias(ctx, s, longest)
	})
}

// listGrantsPagingCase pages through a key's grants, and the grants a
// principal of its own may retire.
func listGrantsPagingCase() *Case {
	return keyCase("kms/list/grants-paging", nil, func(ctx context.Context, s *Session, id string) {
		ops := []types.GrantOperation{types.GrantOperationEncrypt}
		ids := make([]string, 0, pagedItems)

		for i := range pagedItems {
			grant, _ := createGrant(ctx, s, &kms.CreateGrantInput{
				KeyId: aws.String(id), GranteePrincipal: aws.String(pagingPrincipal), Operations: ops,
				RetiringPrincipal: aws.String(pagingPrincipal), Name: aws.String("paging-" + strconv.Itoa(i)),
			})
			ids = append(ids, grant)
		}

		grants := func(limit *int32, marker *string) *string {
			out, _ := call(ctx, s, opListGrants, &kms.ListGrantsInput{KeyId: aws.String(id), Limit: limit, Marker: marker},
				s.side.kms().ListGrants)
			if out == nil {
				return nil
			}

			return out.NextMarker
		}
		retirable := func(limit *int32, marker *string) *string {
			out, _ := call(ctx, s, "ListRetirableGrants",
				&kms.ListRetirableGrantsInput{RetiringPrincipal: aws.String(pagingPrincipal), Limit: limit, Marker: marker},
				s.side.kms().ListRetirableGrants)
			if out == nil {
				return nil
			}

			return out.NextMarker
		}

		pageAll(grants)
		pageAll(retirable)

		for _, n := range limitsFor {
			grants(aws.Int32(n), nil)
			retirable(aws.Int32(n), nil)
		}

		createGrant(ctx, s, &kms.CreateGrantInput{
			KeyId: aws.String(id), GranteePrincipal: aws.String(pagingPrincipal), Operations: ops,
			Name: aws.String(strings.Repeat("n", nameMax)),
		})
		createGrant(ctx, s, &kms.CreateGrantInput{
			KeyId: aws.String(id), GranteePrincipal: aws.String(pagingPrincipal), Operations: ops,
			Name: aws.String(strings.Repeat("n", nameMax+1)),
		})

		// ListRetirableGrants lists the region's grants, so the next run of
		// the case on one server must not find these.
		for _, grant := range ids {
			revoke(ctx, s, id, grant)
		}
	})
}

// listTagsPagingCase pages through a key's tags, and tags a key up to its
// limit and past it.
func listTagsPagingCase() *Case {
	return keyCase("kms/list/tags-paging", nil, func(ctx context.Context, s *Session, id string) {
		tags := make([]types.Tag, 0, tagsPerKeyMax)
		for i := range tagsPerKeyMax {
			tags = append(tags, kmsTag("k"+strconv.Itoa(i), "v"))
		}

		tagKey(ctx, s, id, tags[:pagedItems]...)

		list := func(limit *int32, marker *string) *string {
			out, _ := call(ctx, s, "ListResourceTags",
				&kms.ListResourceTagsInput{KeyId: aws.String(id), Limit: limit, Marker: marker}, s.side.kms().ListResourceTags)
			if out == nil {
				return nil
			}

			return out.NextMarker
		}

		pageAll(list)

		for _, n := range limitsFor {
			list(aws.Int32(n), nil)
		}

		tagKey(ctx, s, id, tags...)
		tagKey(ctx, s, id, kmsTag("one-more", "v"))
		tagKey(ctx, s, id, kmsTag("value", strings.Repeat("v", nameMax)))
		tagKey(ctx, s, id, kmsTag("value", strings.Repeat("v", nameMax+1)))
	})
}

// listPoliciesCase lists a key's policies under each limit.
func listPoliciesCase() *Case {
	return keyCase("kms/list/policies", nil, func(ctx context.Context, s *Session, id string) {
		for _, n := range limitsFor {
			_, _ = call(ctx, s, "ListKeyPolicies", &kms.ListKeyPoliciesInput{KeyId: aws.String(id), Limit: aws.Int32(n)},
				s.side.kms().ListKeyPolicies)
		}
	})
}

// limitsCase sends GenerateRandom and Encrypt their limits and one past.
func limitsCase() *Case {
	return keyCase("kms/limits", nil, func(ctx context.Context, s *Session, id string) {
		for _, n := range []*int32{aws.Int32(1), aws.Int32(randomMax), aws.Int32(randomMax + 1), aws.Int32(-1), nil} {
			_, _ = call(ctx, s, opGenRandom, &kms.GenerateRandomInput{NumberOfBytes: n}, s.side.kms().GenerateRandom)
		}

		for _, n := range []int{grantTokensMax, grantTokensMax + 1} {
			encrypt(ctx, s, &kms.EncryptInput{
				KeyId: aws.String(id), Plaintext: []byte("p"), GrantTokens: slices.Repeat([]string{"token"}, n),
			})
		}
	})
}

// kmsEnforcementCases show that neither side evaluates a key policy or a
// grant, and call the operations neither side builds.
func kmsEnforcementCases() []*Case {
	return []*Case{policyEnforcementCase(), unimplementedCase()}
}

// denyAll is a key policy that denies every KMS action to everyone.
const denyAll = `{"Version":"2012-10-17","Statement":[{"Sid":"deny","Effect":"Deny",` +
	`"Principal":{"AWS":"*"},"Action":"kms:*","Resource":"*"}]}`

// policyEnforcementCase uses a key whose policy denies everything, and a
// grant whose constraint the call does not meet.
func policyEnforcementCase() *Case {
	in := &kms.CreateKeyInput{Policy: aws.String(denyAll), BypassPolicyLockoutSafetyCheck: true}

	return keyCase("kms/policy/enforcement", in, func(ctx context.Context, s *Session, id string) {
		describeKey(ctx, s, id)
		blob := encrypt(ctx, s, plain(id))
		decrypt(ctx, s, &kms.DecryptInput{CiphertextBlob: blob})

		_, token := createGrant(ctx, s, &kms.CreateGrantInput{
			KeyId: aws.String(id), GranteePrincipal: aws.String(grantee),
			Operations:  []types.GrantOperation{types.GrantOperationEncrypt},
			Constraints: &types.GrantConstraints{EncryptionContextEquals: map[string]string{"a": "1"}},
		})
		encrypt(ctx, s, &kms.EncryptInput{KeyId: aws.String(id), Plaintext: []byte("p"), GrantTokens: []string{token}})
		_, _ = call(ctx, s, "PutKeyPolicy",
			&kms.PutKeyPolicyInput{KeyId: aws.String(id), PolicyName: aws.String("default"), Policy: aws.String(denyAll)},
			s.side.kms().PutKeyPolicy)
		encrypt(ctx, s, plain(id))
	})
}

// customKeyStore is a custom key store id no side holds.
const customKeyStore = "cks-1234567890abcdef0"

// unimplementedCase calls each operation of the model neither side builds.
func unimplementedCase() *Case {
	return &Case{
		Name: "kms/unimplemented",
		Body: func(ctx context.Context, s *Session) {
			k := s.side.kms()
			cks := aws.String(customKeyStore)

			_, _ = call(ctx, s, "CreateCustomKeyStore",
				&kms.CreateCustomKeyStoreInput{CustomKeyStoreName: aws.String("store")}, k.CreateCustomKeyStore)
			_, _ = call(ctx, s, "DescribeCustomKeyStores", &kms.DescribeCustomKeyStoresInput{}, k.DescribeCustomKeyStores)
			_, _ = call(ctx, s, "ConnectCustomKeyStore",
				&kms.ConnectCustomKeyStoreInput{CustomKeyStoreId: cks}, k.ConnectCustomKeyStore)
			_, _ = call(ctx, s, "DisconnectCustomKeyStore",
				&kms.DisconnectCustomKeyStoreInput{CustomKeyStoreId: cks}, k.DisconnectCustomKeyStore)
			_, _ = call(ctx, s, "UpdateCustomKeyStore",
				&kms.UpdateCustomKeyStoreInput{CustomKeyStoreId: cks}, k.UpdateCustomKeyStore)
			_, _ = call(ctx, s, "DeleteCustomKeyStore",
				&kms.DeleteCustomKeyStoreInput{CustomKeyStoreId: cks}, k.DeleteCustomKeyStore)
			_, _ = call(ctx, s, "ListKeyRotations", &kms.ListKeyRotationsInput{KeyId: aws.String(noKey)}, k.ListKeyRotations)
			_, _ = call(ctx, s, "UpdatePrimaryRegion",
				&kms.UpdatePrimaryRegionInput{KeyId: aws.String(noKey), PrimaryRegion: aws.String("us-west-2")},
				k.UpdatePrimaryRegion)
		},
	}
}
